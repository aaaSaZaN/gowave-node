package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const NodeRepository = "aaaSaZaN/gowave-node"
const CoreRepository = "XTLS/Xray-core"
const MaxArtifactSize int64 = 128 * 1024 * 1024

var (
	errArtifactRedirectHTTPS = errors.New("artifact redirect must use HTTPS")
	errTooManyRedirects      = errors.New("too many redirects")
	errDownloadStalled       = errors.New("download stalled")
	artifactStallTimeout     = 15 * time.Second
)

type httpStatusError struct {
	code int
}

func (e httpStatusError) Error() string {
	return fmt.Sprintf("download HTTP %d", e.code)
}

func newArtifactTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout: 8 * time.Second,
		}).DialContext,
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// HTTPClient is shared so redirects retain HTTPS, downloads have deadlines,
// and half-open HTTP/2 connections are never reused across retries.
var HTTPClient = &http.Client{
	Timeout:   3 * time.Minute,
	Transport: newArtifactTransport(),
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errArtifactRedirectHTTPS
		}
		if len(via) > 10 {
			return errTooManyRedirects
		}
		return nil
	},
}

type idleCancelReader struct {
	r       io.Reader
	timeout time.Duration
	timer   *time.Timer
	lastErr error
}

func newIdleCancelReader(r io.Reader, timeout time.Duration, cancel context.CancelCauseFunc) *idleCancelReader {
	if timeout <= 0 {
		return &idleCancelReader{r: r}
	}
	return &idleCancelReader{
		r:       r,
		timeout: timeout,
		timer:   time.AfterFunc(timeout, func() { cancel(errDownloadStalled) }),
	}
}

func (i *idleCancelReader) Read(p []byte) (int, error) {
	if i.timer != nil {
		i.timer.Reset(i.timeout)
	}
	n, err := i.r.Read(p)
	if n > 0 && i.timer != nil {
		i.timer.Reset(i.timeout)
	}
	if err != nil && err != io.EOF {
		i.lastErr = err
	}
	return n, err
}

func (i *idleCancelReader) Stop() {
	if i.timer != nil {
		i.timer.Stop()
	}
}

func fetchBytes(ctx context.Context, raw string, limit int64) ([]byte, error) {
	readCtx, cancelRead := context.WithCancelCause(ctx)
	defer cancelRead(nil)
	res, err := fetchArtifact(readCtx, raw, limit)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body := newIdleCancelReader(res.Body, artifactStallTimeout, cancelRead)
	defer body.Stop()
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		if errors.Is(context.Cause(readCtx), errDownloadStalled) {
			return nil, fmt.Errorf("%w: %v", errDownloadStalled, err)
		}
		return nil, err
	}
	if len(b) == 0 || int64(len(b)) > limit {
		return nil, errors.New("empty or oversized artifact")
	}
	return b, nil
}

func fetchArtifact(ctx context.Context, raw string, limit int64) (*http.Response, error) {
	return fetchArtifactConditional(ctx, raw, limit, "", "")
}

func fetchArtifactConditional(ctx context.Context, raw string, limit int64, etag, lastModified string) (*http.Response, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("artifact URL must use HTTPS")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "gowave-node")
	conditional := false
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
		conditional = true
	}
	if lastModified != "" {
		req.Header.Set("If-Modified-Since", lastModified)
		conditional = true
	}
	res, err := HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	if conditional && res.StatusCode == http.StatusNotModified {
		return res, nil
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, httpStatusError{code: res.StatusCode}
	}
	if res.ContentLength > limit {
		res.Body.Close()
		return nil, errors.New("artifact too large")
	}
	return res, nil
}
func checksumFromManifest(data []byte, name string) (string, error) {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name && len(fields[0]) == 64 {
			if _, err := hex.DecodeString(fields[0]); err == nil {
				return strings.ToLower(fields[0]), nil
			}
		}
		// Xray's per-archive .dgst includes several algorithms.
		if len(fields) == 2 && (fields[0] == "SHA2-256=" || fields[0] == "SHA256=") && len(fields[1]) == 64 {
			if _, err := hex.DecodeString(fields[1]); err == nil {
				return strings.ToLower(fields[1]), nil
			}
		}
	}
	return "", errors.New("SHA-256 entry missing for " + name)
}

// FetchPinnedTarGzExecutable downloads a .tar.gz archive, checks it against
// the expected SHA-256 and extracts binaryName from it to dest.
func FetchPinnedTarGzExecutable(ctx context.Context, raw, sha256Hex, binaryName, dest string) error {
	data, err := fetchBytes(ctx, raw, MaxArtifactSize)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != sha256Hex {
		return errors.New("artifact checksum mismatch")
	}
	_, err = extractTarGz(data, binaryName, dest)
	return err
}
func DownloadReleaseBinary(release ReleaseInfo, asset ReleaseAsset, name string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	digest := strings.TrimPrefix(asset.Digest, "sha256:")
	if len(digest) != 64 {
		digest = ""
		for _, candidate := range release.Assets {
			lower := strings.ToLower(candidate.Name)
			if candidate.Name != asset.Name+".dgst" && candidate.Name != asset.Name+".sha256" && lower != "checksums.txt" && lower != "sha256sums" && lower != "sha256sums.txt" {
				continue
			}
			data, err := fetchBytes(ctx, candidate.BrowserDownloadURL, 4*1024*1024)
			if err != nil {
				return "", err
			}
			digest, err = checksumFromManifest(data, asset.Name)
			if err == nil {
				break
			}
		}
	}
	if digest == "" {
		return "", errors.New("release has no SHA-256 digest for " + asset.Name)
	}
	data, err := fetchBytes(ctx, asset.BrowserDownloadURL, MaxArtifactSize)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), digest) {
		return "", errors.New("artifact SHA-256 mismatch")
	}
	return saveBinary(data, asset.Name, name)
}
func ValidateNodeBinary(path string) error {
	out, err := binaryOutput(path, "version")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(out), "gowave-node v") {
		return errors.New("download is not a gowave-node Go executable")
	}
	return nil
}

// PrepareCore only stages a candidate. Activation follows successful config validation.
func PrepareCore(ctx context.Context, target string, geodata interface{}) (string, error) {
	raw, err := json.Marshal(geodata)
	if err != nil {
		return "", err
	}
	var cfg struct {
		Core *struct {
			URL    string `json:"url"`
			SHA256 string `json:"sha256"`
		} `json:"core"`
	}
	if err = json.Unmarshal(raw, &cfg); err != nil {
		return "", err
	}
	if cfg.Core == nil {
		if _, err := os.Stat(target + ".stock"); err == nil {
			a, e1 := os.ReadFile(target)
			b, e2 := os.ReadFile(target + ".stock")
			if e1 == nil && e2 == nil && sha256.Sum256(a) == sha256.Sum256(b) {
				return target, nil
			}
			return target + ".stock", nil
		}
		return target, nil
	}
	if len(cfg.Core.SHA256) != 64 {
		return "", errors.New("custom core requires SHA-256")
	}
	if _, err = hex.DecodeString(cfg.Core.SHA256); err != nil {
		return "", errors.New("invalid custom core SHA-256")
	}
	// Reuse the active core only after hashing it, rather than trusting a marker.
	if data, err := os.ReadFile(target); err == nil {
		sum := sha256.Sum256(data)
		if strings.EqualFold(hex.EncodeToString(sum[:]), cfg.Core.SHA256) {
			return target, nil
		}
	}
	data, err := fetchBytes(ctx, cfg.Core.URL, MaxArtifactSize)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), cfg.Core.SHA256) {
		return "", errors.New("custom core SHA-256 mismatch")
	}
	path, err := saveBinary(data, "core", "rw-core")
	if err != nil {
		return "", err
	}
	if err = ValidateCoreBinary(path); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}
func Backup(target, suffix string) error {
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	in, err := os.Open(target)
	if err != nil {
		return err
	}
	defer in.Close()
	f, err := os.CreateTemp(filepath.Dir(target), ".backup-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, in)
	if err == nil {
		err = f.Chmod(0755)
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), target+suffix)
}
func ActivateCore(candidate, target string) error {
	if candidate == target {
		return nil
	}
	if _, err := os.Stat(target + ".stock"); errors.Is(err, os.ErrNotExist) {
		if err := Backup(target, ".stock"); err != nil {
			return err
		}
	}
	if err := Backup(target, ".previous"); err != nil {
		return err
	}
	// Copy the candidate: a managed stock artifact must survive reset.
	f, err := os.CreateTemp(filepath.Dir(target), ".core-*")
	if err != nil {
		return err
	}
	f.Close()
	defer os.Remove(f.Name())
	if err = CopyFile(candidate, f.Name()); err != nil {
		return err
	}
	return AtomicReplace(f.Name(), target)
}
func ResetCore(target string) error {
	if _, err := os.Stat(target + ".stock"); err != nil {
		return errors.New("no managed stock core is available")
	}
	return ActivateCore(target+".stock", target)
}
func HasNetAdmin() bool {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "CapEff:") {
			n, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "CapEff:")), 16, 64)
			return err == nil && n&(1<<12) != 0
		}
	}
	return false
}

func IsCustomCore(path string) bool {
	active, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	stock, err := os.ReadFile(path + ".stock")
	if err == nil {
		return sha256.Sum256(active) != sha256.Sum256(stock)
	}
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && filepath.Base(resolved) == "xray-custom"
}
