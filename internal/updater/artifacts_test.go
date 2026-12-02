package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfiguredGeodata(t *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(writer, "panel IP data"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest/download/geoip.dat":
			http.Redirect(w, r, "/geoip.dat", http.StatusFound)
		case "/geoip.dat":
			io.WriteString(w, "custom IP data")
		case "/geosite.dat":
			io.WriteString(w, "custom site data")
		case "/panel.dat.gz":
			w.Write(compressed.Bytes())
		case "/corrupt.dat.gz":
			w.Write(compressed.Bytes()[:compressed.Len()-1])
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	previous := HTTPClient
	HTTPClient = server.Client()
	defer func() { HTTPClient = previous }()

	dir := t.TempDir()
	t.Setenv("XRAY_LOCATION_ASSET", dir)
	t.Setenv("GEOIP_URL", server.URL+"/releases/latest/download/geoip.dat")
	t.Setenv("GEOSITE_URL", "")
	sitePath := filepath.Join(dir, "geosite.dat")
	if err := os.WriteFile(sitePath, []byte("local sites"), 0644); err != nil {
		t.Fatal(err)
	}
	checkFile := func(name, want string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v; want %q", name, data, err, want)
		}
	}
	if err := EnsureGeodata(dir); err != nil {
		t.Fatal(err)
	}
	checkFile("geoip.dat", "custom IP data")
	checkFile("geosite.dat", "local sites")

	if err := os.WriteFile(filepath.Join(dir, "geoip.dat"), []byte("old IP data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureGeodata(dir); err != nil {
		t.Fatal(err)
	}
	checkFile("geoip.dat", "old IP data")

	panel := map[string]any{"assets": []geodataAsset{
		{File: "geoip.dat", URL: server.URL + "/panel.dat.gz"},
		{File: "extra.dat", URL: server.URL + "/geosite.dat"},
	}}
	finish, err := PrepareAssets(context.Background(), dir, panel)
	if err != nil {
		t.Fatal(err)
	}
	checkFile("geoip.dat", "panel IP data")
	checkFile("extra.dat", "custom site data")
	if err := finish(false); err != nil {
		t.Fatal(err)
	}
	checkFile("geoip.dat", "old IP data")
	if _, err := os.Stat(filepath.Join(dir, "extra.dat")); !os.IsNotExist(err) {
		t.Fatalf("new asset should be removed on rollback, got %v", err)
	}
	panel["assets"].([]geodataAsset)[1].URL = server.URL + "/corrupt.dat.gz"
	if _, err := PrepareAssets(context.Background(), dir, panel); err == nil {
		t.Fatal("accepted a truncated gzip asset")
	}
	checkFile("geoip.dat", "old IP data")

	t.Setenv("GEOSITE_URL", server.URL+"/missing")
	if err := RefreshGeodata(dir); err == nil {
		t.Fatal("accepted a failed geosite download")
	}
	checkFile("geoip.dat", "old IP data")
	checkFile("geosite.dat", "local sites")
	t.Setenv("GEOSITE_URL", server.URL+"/geosite.dat")
	t.Setenv("GEOIP_URL", server.URL+"/panel.dat.gz")
	if err := RefreshGeodata(dir); err != nil {
		t.Fatal(err)
	}
	checkFile("geoip.dat", "panel IP data")
	checkFile("geosite.dat", "custom site data")
}

func TestPrepareAssetsRejectsInvalidTargets(t *testing.T) {
	for _, file := range []string{"../geoip.dat", "sub/geoip.dat", "rw-core", "xray.json"} {
		t.Run(file, func(t *testing.T) {
			config := map[string]any{"assets": []geodataAsset{{File: file}}}
			if _, err := PrepareAssets(context.Background(), t.TempDir(), config); err == nil || !strings.Contains(err.Error(), "plain .dat filename") {
				t.Fatalf("invalid target %q returned %v", file, err)
			}
		})
	}
}

func TestLocalCoreDownload(t *testing.T) {
	binary := []byte("#!/bin/sh\necho 'Xray 26.11.1'\n")
	var zipFile, tarFile bytes.Buffer
	zipWriter := zip.NewWriter(&zipFile)
	entry, err := zipWriter.Create("release/xray")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := zipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	gzipWriter := gzip.NewWriter(&tarFile)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{Name: "release/xray", Mode: 0755, Size: int64(len(binary))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tarWriter.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"/xray": binary, "/xray.zip": zipFile.Bytes(), "/xray.tar.gz": tarFile.Bytes(), "/xray.tgz": tarFile.Bytes()}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases/latest/download/xray.zip" {
			http.Redirect(w, r, "/xray.zip", http.StatusFound)
			return
		}
		w.Write(files[r.URL.Path])
	}))
	defer server.Close()
	previous := HTTPClient
	HTTPClient = server.Client()
	defer func() { HTTPClient = previous }()

	tarDigest := sha256.Sum256(tarFile.Bytes())
	for _, tc := range []struct {
		path, checksum string
	}{
		{"/xray", ""},
		{"/releases/latest/download/xray.zip?token=test", ""},
		{"/xray.tar.gz", ""},
		{"/xray.tgz", hex.EncodeToString(tarDigest[:])},
	} {
		path, err := DownloadLocalCore(context.Background(), server.URL+tc.path, tc.checksum)
		if err != nil {
			t.Fatal(tc.path, err)
		}
		content, err := os.ReadFile(path)
		os.Remove(path)
		if err != nil || !bytes.Equal(content, binary) {
			t.Fatalf("%s: got %q, %v", tc.path, content, err)
		}
	}
	if path, err := DownloadLocalCore(context.Background(), server.URL+"/xray.zip", strings.Repeat("0", 64)); err == nil {
		os.Remove(path)
		t.Fatal("accepted mismatched archive digest")
	}
}

func TestAssetSelectionRejectsWrongProductOSAndChecksums(t *testing.T) {
	for _, assets := range [][]ReleaseAsset{
		{{Name: "gowave-node-linux-amd64.sha256"}}, {{Name: "unrelated-linux-amd64"}}, {{Name: "gowave-node-windows-amd64"}}, {{Name: "gowave-node-linux-arm64"}},
	} {
		if asset, err := MatchAsset(assets, "linux", "amd64", "gowave-node"); err == nil {
			t.Fatalf("accepted %s", asset.Name)
		}
	}
}
func TestChecksums(t *testing.T) {
	sum := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, line := range []string{sum + "  binary", sum + " *binary", "SHA2-256= " + sum} {
		digest, err := checksumFromManifest([]byte(line), "binary")
		if err != nil || digest != sum {
			t.Fatal(digest, err)
		}
	}
	if _, err := checksumFromManifest([]byte(sum+"  other"), "binary"); err == nil {
		t.Fatal("accepted checksum of another asset")
	}
}
func TestCoreResetRetainsStockAndRollback(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "rw-core")
	candidate := filepath.Join(dir, "candidate")
	os.WriteFile(target, []byte("stock"), 0700)
	os.WriteFile(candidate, []byte("custom"), 0700)
	if err := ActivateCore(candidate, target); err != nil {
		t.Fatal(err)
	}
	if err := ResetCore(target); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(target)
	if string(content) != "stock" {
		t.Fatal(string(content))
	}
	if err := Rollback(target); err != nil {
		t.Fatal(err)
	}
	content, _ = os.ReadFile(target)
	if string(content) != "custom" {
		t.Fatal("rollback did not restore preceding core")
	}
	content, _ = os.ReadFile(target + ".stock")
	if string(content) != "stock" {
		t.Fatal("stock artifact consumed")
	}
}

func TestStockUpgradeRemainsDefault(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "rw-core")
	candidate := filepath.Join(dir, "new-core")
	os.WriteFile(target, []byte("old"), 0700)
	os.WriteFile(target+".stock", []byte("old"), 0700)
	os.WriteFile(candidate, []byte("new"), 0700)
	if err := InstallStockCore(candidate, target); err != nil {
		t.Fatal(err)
	}
	path, err := PrepareCore(context.Background(), target, nil)
	if err != nil || path != target {
		t.Fatalf("stock upgrade would be reverted: %s %v", path, err)
	}
	if err := Rollback(target); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{target, target + ".stock"} {
		data, _ := os.ReadFile(file)
		if string(data) != "old" {
			t.Fatalf("%s: %s", file, data)
		}
	}
}
func TestVerifiedRawDownloadIsExecutable(t *testing.T) {
	content := []byte("#!/bin/sh\necho 'gowave-node vtest'\n")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(content) }))
	defer server.Close()
	previous := HTTPClient
	HTTPClient = server.Client()
	defer func() { HTTPClient = previous }()
	sum := sha256.Sum256(content)
	asset := ReleaseAsset{Name: "gowave-node-linux-amd64", BrowserDownloadURL: server.URL + "/binary", Digest: "sha256:" + hex.EncodeToString(sum[:])}
	path, err := DownloadReleaseBinary(ReleaseInfo{}, asset, "gowave-node")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	if err := ValidateNodeBinary(path); err != nil {
		t.Fatal(err)
	}
	asset.Digest = "sha256:" + strings.Repeat("0", 64)
	if path, err := DownloadReleaseBinary(ReleaseInfo{}, asset, "gowave-node"); err == nil {
		os.Remove(path)
		t.Fatal("accepted mismatched digest")
	}
}

func TestDirectCoreLinkSurvivesPanelStart(t *testing.T) {
	content := []byte("#!/bin/sh\necho 'Xray 26.11.1'\n")
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	entry, err := zw.Create("xray")
	if err != nil {
		t.Fatal(err)
	}
	entry.Write(content)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".zip") {
			w.Write(archive.Bytes())
			return
		}
		w.Write(content)
	}))
	defer server.Close()
	previous := HTTPClient
	HTTPClient = server.Client()
	defer func() { HTTPClient = previous }()

	for _, link := range []string{"/Xray-linux-64", "/Xray-linux-64.zip?sig=abc"} {
		target := filepath.Join(t.TempDir(), "rw-core")
		if err := os.WriteFile(target, []byte("old"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target+".stock", []byte("old"), 0755); err != nil {
			t.Fatal(err)
		}
		path, err := DownloadAndSaveBinary(server.URL+link, "rw-core")
		if err != nil {
			t.Fatal(link, err)
		}
		if err := ValidateCoreBinary(path); err != nil {
			t.Fatal(link, err)
		}
		if err := InstallStockCore(path, target); err != nil {
			t.Fatal(link, err)
		}
		CommitUpdate(target)
		candidate, err := PrepareCore(context.Background(), target, nil)
		if err != nil || candidate != target {
			t.Fatalf("%s: panel start selected %q: %v", link, candidate, err)
		}
		if data, _ := os.ReadFile(target); !bytes.Equal(data, content) {
			t.Fatalf("%s: active core is %q", link, data)
		}
	}
}

func TestDirectCoreLinkRejectsPlainHTTP(t *testing.T) {
	if path, err := DownloadAndSaveBinary("http://example.org/Xray-linux-64", "rw-core"); err == nil {
		os.Remove(path)
		t.Fatal("accepted plain HTTP link")
	}
}

func TestUpdateLockExcludesConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "binary")
	unlock, err := LockTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := LockTarget(path); err == nil {
		second()
		t.Fatal("concurrent update lock accepted")
	}
	unlock()
	third, err := LockTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	third()
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestReleaseSelectionNeverSubstitutesMissingVersion(t *testing.T) {
	previous := HTTPClient
	defer func() { HTTPClient = previous }()
	var paths []string
	HTTPClient = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		status := 404
		body := `{"message":"not found"}`
		if strings.HasSuffix(r.URL.Path, "/latest") {
			status = 200
			body = `{"tag_name":"v1.2.3","prerelease":false}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	if _, err := FetchRelease(NodeRepository, "missing"); err == nil {
		t.Fatal("missing release accepted")
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "/latest") {
			t.Fatal("missing version fell back to latest")
		}
	}
	release, err := FetchRelease(NodeRepository, "latest")
	if err != nil || release.TagName != "v1.2.3" {
		t.Fatal(release, err)
	}
}

func TestStockUpgradeCopyFailureClearsPendingMarker(t *testing.T) {
	target := filepath.Join(t.TempDir(), "rw-core")
	if err := os.WriteFile(target, []byte("old"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := InstallStockCore(target+".missing", target); err == nil {
		t.Fatal("missing candidate accepted")
	}
	if _, err := os.Stat(target + ".stock.pending"); !os.IsNotExist(err) {
		t.Fatalf("pending marker remains: %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "old" {
		t.Fatalf("active core changed: %q %v", data, err)
	}
}

func TestCommitUpdateRemovesBackups(t *testing.T) {
	target := filepath.Join(t.TempDir(), "core")
	for _, suffix := range []string{"", ".stock", ".previous", ".stock.previous", ".stock.pending"} {
		if err := os.WriteFile(target+suffix, []byte("core"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	CommitUpdate(target)
	CommitUpdate(target)
	for _, suffix := range []string{".previous", ".stock.previous", ".stock.pending"} {
		if _, err := os.Stat(target + suffix); !os.IsNotExist(err) {
			t.Errorf("%s remains: %v", suffix, err)
		}
	}
	for _, suffix := range []string{"", ".stock"} {
		if _, err := os.Stat(target + suffix); err != nil {
			t.Errorf("%s removed: %v", suffix, err)
		}
	}
}
