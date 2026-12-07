package updater

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const geodataStateFile = ".geodata-state.json"

var (
	// geodataPrepareTimeout keeps panel-triggered geodata refreshes below a 15s
	// client timeout so failures report their cause instead of hanging until
	// the panel drops the connection.
	geodataPrepareTimeout = 14 * time.Second
	geodataStallTimeout   = 10 * time.Second
)

type geodataAsset struct {
	URL         string `json:"url"`
	File        string `json:"file"`
	minimumSize int64
}

type geodataCacheEntry struct {
	URL          string `json:"url"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"lastModified,omitempty"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
}

type geodataOptions struct {
	allowCachedFallback bool
	perAssetTimeout     time.Duration
	stallTimeout        time.Duration
}

type stagedGeodataFile struct {
	name        string
	changed     bool
	minimumSize int64
	entry       *geodataCacheEntry
}

// StagedGeodata holds panel geodata downloaded into a private staging directory
// before acquiring the lifecycle write lock and swapping active .dat files.
type StagedGeodata struct {
	dir       string
	stage     string
	files     []stagedGeodataFile
	installed bool
}

// Discard removes staged temporary files when Install is not called.
func (s *StagedGeodata) Discard() {
	if s == nil || s.installed || s.stage == "" {
		return
	}
	_ = os.RemoveAll(s.stage)
	s.stage = ""
}

// Install atomically replaces changed geodata files in dir and returns a
// finalizer that commits metadata or restores the previous files on rollback.
func (s *StagedGeodata) Install() (_ func(bool) error, err error) {
	if s == nil || len(s.files) == 0 {
		return nil, nil
	}
	unlock, err := LockTarget(filepath.Join(s.dir, "geodata"))
	if err != nil {
		return nil, err
	}
	previous := filepath.Join(s.stage, "previous")
	backups := make(map[string]string, len(s.files))
	var installed []string
	hasChanges := false
	for _, f := range s.files {
		if f.changed {
			hasChanges = true
			break
		}
	}
	if !hasChanges {
		defer unlock()
		for _, f := range s.files {
			target := filepath.Join(s.dir, f.name)
			if fi, statErr := os.Stat(target); statErr != nil || !fi.Mode().IsRegular() || fi.Size() <= f.minimumSize {
				return nil, fmt.Errorf("cached geodata %s is no longer available", f.name)
			}
		}
		stage := s.stage
		s.installed = true
		s.stage = ""
		return nil, os.RemoveAll(stage)
	}
	stage := s.stage
	finish := func(commit bool) error {
		defer unlock()
		var finishErr error
		if commit {
			updates := make(map[string]geodataCacheEntry, len(s.files))
			for _, f := range s.files {
				if f.entry != nil {
					updates[f.name] = *f.entry
				}
			}
			if len(updates) > 0 {
				finishErr = errors.Join(finishErr, mergeGeodataState(s.dir, updates))
			}
		} else {
			var restoreErr error
			for _, target := range installed {
				if backup := backups[target]; backup != "" {
					restoreErr = errors.Join(restoreErr, os.Rename(backup, target))
				} else {
					restoreErr = errors.Join(restoreErr, os.Remove(target))
				}
			}
			if restoreErr != nil {
				return fmt.Errorf("restore geodata from %s: %w", previous, restoreErr)
			}
		}
		return errors.Join(finishErr, os.RemoveAll(stage))
	}
	defer func() {
		if err != nil {
			s.installed = true
			s.stage = ""
			err = errors.Join(err, finish(false))
		}
	}()
	if err := os.Mkdir(previous, 0700); err != nil {
		return nil, err
	}
	for _, f := range s.files {
		target := filepath.Join(s.dir, f.name)
		if !f.changed {
			if fi, statErr := os.Stat(target); statErr != nil || !fi.Mode().IsRegular() || fi.Size() <= f.minimumSize {
				return nil, fmt.Errorf("cached geodata %s is no longer available", f.name)
			}
			continue
		}
		backup := filepath.Join(previous, f.name)
		if err := backupGeodata(target, backup); err == nil {
			backups[target] = backup
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("back up geodata %s: %w", f.name, err)
		}
	}
	for _, f := range s.files {
		if !f.changed {
			continue
		}
		target := filepath.Join(s.dir, f.name)
		if err := os.Rename(filepath.Join(stage, f.name), target); err != nil {
			return nil, err
		}
		installed = append(installed, target)
	}
	s.installed = true
	s.stage = ""
	return finish, nil
}

// StageAssets validates and downloads panel-configured geodata into a temporary
// directory without mutating active .dat files or taking the target lock.
func StageAssets(ctx context.Context, dir string, geodata interface{}) (*StagedGeodata, error) {
	assets, err := parseGeodataAssets(geodata)
	if err != nil || len(assets) == 0 {
		return nil, err
	}
	stageCtx, cancel := context.WithTimeout(ctx, geodataPrepareTimeout)
	defer cancel()
	return stageAllGeodata(ctx, stageCtx, dir, assets, geodataOptions{
		allowCachedFallback: true,
		perAssetTimeout:     geodataPrepareTimeout,
		stallTimeout:        geodataStallTimeout,
	})
}

// PrepareAssets publishes the panel's files for Xray's configuration check.
// The caller commits them after readiness or restores the previous files.
func PrepareAssets(ctx context.Context, dir string, geodata interface{}) (func(bool) error, error) {
	staged, err := StageAssets(ctx, dir, geodata)
	if err != nil || staged == nil {
		return nil, err
	}
	defer staged.Discard()
	return staged.Install()
}

func parseGeodataAssets(geodata interface{}) ([]geodataAsset, error) {
	raw, err := json.Marshal(geodata)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Assets []geodataAsset `json:"assets"`
	}
	if err = json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	return cfg.Assets, nil
}

func installGeodata(ctx context.Context, dir string, assets []geodataAsset) (func(bool) error, error) {
	staged, err := stageAllGeodata(ctx, ctx, dir, assets, geodataOptions{
		allowCachedFallback: false,
		perAssetTimeout:     2 * time.Minute,
		stallTimeout:        artifactStallTimeout,
	})
	if err != nil || staged == nil {
		return nil, err
	}
	defer staged.Discard()
	return staged.Install()
}

func stageAllGeodata(parentCtx, workCtx context.Context, dir string, assets []geodataAsset, opts geodataOptions) (*StagedGeodata, error) {
	seen := make(map[string]bool, len(assets))
	for _, asset := range assets {
		name := asset.File
		if name == ".dat" || !strings.HasSuffix(name, ".dat") || strings.ContainsAny(name, "/\\\x00") {
			return nil, fmt.Errorf("geodata asset must be a plain .dat filename: %q", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate geodata asset: %q", name)
		}
		seen[name] = true
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(dir, ".geodata-*")
	if err != nil {
		return nil, err
	}
	state := loadGeodataState(dir)
	result := &StagedGeodata{
		dir:   dir,
		stage: stage,
		files: make([]stagedGeodataFile, 0, len(assets)),
	}
	for _, asset := range assets {
		target := filepath.Join(dir, asset.File)
		prev, hasPrev := state[asset.File]
		sameURL := hasPrev && prev.URL == asset.URL
		hasDiskFile := regularFileAbove(target, asset.minimumSize)
		var etag, lastModified string
		if sameURL && hasDiskFile && matchesCacheEntry(target, prev) {
			etag = prev.ETag
			lastModified = prev.LastModified
		}

		started := time.Now()
		entry, notModified, transient, err := stageGeodata(workCtx, filepath.Join(stage, asset.File), asset, etag, lastModified, opts)
		if err != nil {
			if opts.allowCachedFallback && sameURL && hasDiskFile && transient && parentCtx.Err() == nil {
				log.Printf("[GEODATA] Failed to refresh %s (%v); reusing cached file", asset.File, err)
				result.files = append(result.files, stagedGeodataFile{
					name:        asset.File,
					changed:     false,
					minimumSize: asset.minimumSize,
				})
				continue
			}
			result.Discard()
			return nil, fmt.Errorf("download geodata %s: %w", asset.File, err)
		}
		if notModified {
			log.Printf("[GEODATA] %s unchanged (304 Not Modified)", asset.File)
			result.files = append(result.files, stagedGeodataFile{
				name:        asset.File,
				changed:     false,
				minimumSize: asset.minimumSize,
			})
			continue
		}
		log.Printf("[GEODATA] Downloaded %s (%d bytes in %s)", asset.File, entry.Size, time.Since(started).Round(time.Millisecond))
		result.files = append(result.files, stagedGeodataFile{
			name:        asset.File,
			changed:     true,
			minimumSize: asset.minimumSize,
			entry:       entry,
		})
	}
	return result, nil
}

func backupGeodata(target, backup string) error {
	info, err := os.Lstat(target)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(target)
		if err != nil {
			return err
		}
		return os.Symlink(link, backup)
	}
	if !info.Mode().IsRegular() {
		return errors.New("geodata target is not a regular file")
	}
	if err := os.Link(target, backup); err == nil {
		return nil
	}
	if err := CopyFile(target, backup); err != nil {
		return err
	}
	return os.Chmod(backup, info.Mode().Perm())
}

func stageGeodata(ctx context.Context, target string, asset geodataAsset, etag, lastModified string, opts geodataOptions) (*geodataCacheEntry, bool, bool, error) {
	timeout := opts.perAssetTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	readCtx, cancelRead := context.WithCancelCause(reqCtx)
	defer cancelRead(nil)

	res, err := fetchArtifactConditional(readCtx, asset.URL, MaxArtifactSize, etag, lastModified)
	if err != nil {
		return nil, false, isTransientFetchError(err), err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotModified {
		return nil, true, false, nil
	}

	body := newIdleCancelReader(res.Body, opts.stallTimeout, cancelRead)
	defer body.Stop()
	wire := &io.LimitedReader{R: body, N: MaxArtifactSize + 1}
	buffer := bufio.NewReader(wire)
	header, peekErr := buffer.Peek(2)
	if peekErr != nil && peekErr != io.EOF {
		if errors.Is(context.Cause(readCtx), errDownloadStalled) {
			return nil, false, true, fmt.Errorf("%w: %v", errDownloadStalled, peekErr)
		}
		if body.lastErr != nil || reqCtx.Err() != nil {
			return nil, false, true, peekErr
		}
	}
	var reader io.Reader = buffer
	if (len(header) == 2 && header[0] == 0x1f && header[1] == 0x8b) ||
		(!res.Uncompressed && strings.HasSuffix(res.Request.URL.Path, ".gz")) {
		gz, err := gzip.NewReader(buffer)
		if err != nil {
			if errors.Is(context.Cause(readCtx), errDownloadStalled) {
				return nil, false, true, fmt.Errorf("%w: %v", errDownloadStalled, err)
			}
			return nil, false, body.lastErr != nil || reqCtx.Err() != nil, err
		}
		defer gz.Close()
		reader = gz
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return nil, false, false, err
	}
	hasher := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(reader, MaxArtifactSize+1))
	if err = errors.Join(copyErr, out.Chmod(0644), out.Close()); err != nil {
		_ = os.Remove(target)
		if errors.Is(context.Cause(readCtx), errDownloadStalled) {
			return nil, false, true, fmt.Errorf("%w: %v", errDownloadStalled, err)
		}
		transient := copyErr != nil && (body.lastErr != nil || reqCtx.Err() != nil)
		return nil, false, transient, err
	}
	if size <= asset.minimumSize || size > MaxArtifactSize || wire.N == 0 {
		_ = os.Remove(target)
		return nil, false, false, errors.New("invalid geodata size")
	}
	return &geodataCacheEntry{
		URL:          asset.URL,
		ETag:         res.Header.Get("ETag"),
		LastModified: res.Header.Get("Last-Modified"),
		Size:         size,
		SHA256:       hex.EncodeToString(hasher.Sum(nil)),
	}, false, false, nil
}

func isTransientFetchError(err error) bool {
	var statusErr httpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.code == http.StatusTooManyRequests || statusErr.code >= http.StatusInternalServerError
	}
	if errors.Is(err, errArtifactRedirectHTTPS) || errors.Is(err, errTooManyRedirects) {
		return false
	}
	if errors.Is(err, errDownloadStalled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

func regularFileAbove(path string, minSize int64) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Size() > minSize
}

func matchesCacheEntry(path string, entry geodataCacheEntry) bool {
	if entry.SHA256 == "" {
		return false
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != entry.Size {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return false
	}
	return strings.EqualFold(hex.EncodeToString(hasher.Sum(nil)), entry.SHA256)
}

func loadGeodataState(dir string) map[string]geodataCacheEntry {
	data, err := os.ReadFile(filepath.Join(dir, geodataStateFile))
	if err != nil {
		return map[string]geodataCacheEntry{}
	}
	var state map[string]geodataCacheEntry
	if err := json.Unmarshal(data, &state); err != nil || state == nil {
		return map[string]geodataCacheEntry{}
	}
	return state
}

func mergeGeodataState(dir string, updates map[string]geodataCacheEntry) error {
	state := loadGeodataState(dir)
	for name, entry := range updates {
		state[name] = entry
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".geodata-state-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Chmod(0644), tmp.Close()); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, geodataStateFile)); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
