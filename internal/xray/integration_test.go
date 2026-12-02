package xray

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aaaSaZaN/gowave-node/internal/config"
	"github.com/aaaSaZaN/gowave-node/internal/plugin"
	"github.com/aaaSaZaN/gowave-node/internal/updater"
	"github.com/xtls/xray-core/common/geodata"
	"google.golang.org/protobuf/proto"
)

func TestRealCoreLifecycle(t *testing.T) {
	core := os.Getenv("GOWAVE_NODE_TEST_CORE")
	if core == "" {
		t.Skip("set GOWAVE_NODE_TEST_CORE to run real-core integration")
	}
	dir := t.TempDir()
	socket := filepath.Join(dir, "api.sock")
	p := &ProcessManager{execPath: core, assetDir: dir}
	defer p.CloseConfigSocket()
	cfg := GenerateApiConfig(map[string]interface{}{
		"inbounds": []interface{}{map[string]interface{}{
			"tag": "ss2022", "listen": "127.0.0.1", "port": 0, "protocol": "shadowsocks",
			"settings": map[string]interface{}{
				"method": "2022-blake3-aes-128-gcm", "password": "AAAAAAAAAAAAAAAAAAAAAA==", "network": "tcp",
				"clients": []interface{}{map[string]interface{}{"email": "seed", "password": "AQEBAQEBAQEBAQEBAQEBAQ=="}},
			},
		}},
		"outbounds": []interface{}{map[string]interface{}{"tag": "direct", "protocol": "freedom"}},
	}, TorrentBlockerState{}, InternalConfig{XtlsApiSocketPath: socket}, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.ValidateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := p.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	client := NewClient(socket)
	defer client.Close()
	var err error
	for ctx.Err() == nil {
		call, done := context.WithTimeout(ctx, 200*time.Millisecond)
		_, err = client.GetSysStats(call)
		done()
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := client.AddUser(ctx, UserConfig{Type: "shadowsocks22", Tag: "ss2022", Username: "00123", Password: "AgICAgICAgICAgICAgICAg=="}); err != nil {
		t.Fatalf("add Shadowsocks 2022 user: %v", err)
	}
	if err := client.RemoveUser(ctx, "ss2022", "00123"); err != nil {
		t.Fatalf("remove Shadowsocks 2022 user: %v", err)
	}
	if err = p.Stop(); err != nil {
		t.Fatal(err)
	}
	if p.GetStatus().Up {
		t.Fatal("core still reported up after stop")
	}
}

func TestRealCoreGeodata(t *testing.T) {
	core := os.Getenv("GOWAVE_NODE_TEST_CORE")
	if core == "" {
		t.Skip("set GOWAVE_NODE_TEST_CORE to run real-core integration")
	}
	data, err := proto.Marshal(&geodata.GeoIPList{Entry: []*geodata.GeoIP{{
		Code: "TEST",
		Cidr: []*geodata.CIDR{{Ip: []byte{127, 0, 0, 0}, Prefix: 8}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/geoip.dat.gz" {
			_, _ = w.Write(compressed.Bytes())
		} else {
			_, _ = w.Write([]byte("invalid GeoIP"))
		}
	}))
	defer server.Close()
	savedClient := updater.HTTPClient
	t.Cleanup(func() { updater.HTTPClient = savedClient })
	updater.HTTPClient = server.Client()
	t.Setenv("GEOIP_URL", server.URL+"/broken.dat")

	dir := t.TempDir()
	target := filepath.Join(dir, "geoip.dat")
	if err := os.WriteFile(target, []byte("old GeoIP"), 0644); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "api.sock")
	process := &ProcessManager{execPath: core, assetDir: dir, configPath: filepath.Join(dir, "config.json")}
	defer process.Stop()
	client := NewClient(socket)
	defer client.Close()
	controller := NewController(&config.Config{XtlsApiSocketPath: socket}, NewStateManager(),
		process, client, plugin.NewService(nil), func() interface{} { return nil }, "test")

	for _, step := range []struct {
		path, hash string
		wantStart  bool
	}{
		{"/geoip.dat.gz", "valid", true},
		{"/broken.dat", "invalid", false},
	} {
		var request StartXrayRequest
		request.Internals.Hashes = HashesInfo{EmptyConfig: step.hash, Inbounds: []InboundHashInfo{}}
		request.XrayConfig = map[string]interface{}{
			"geodata": map[string]interface{}{
				"cron":     "0 4 * * *",
				"outbound": "direct",
				"assets":   []map[string]string{{"file": "geoip.dat", "url": server.URL + step.path}},
			},
			"outbounds": []map[string]string{{"tag": "direct", "protocol": "freedom"}},
			"routing": map[string]interface{}{"rules": []map[string]interface{}{
				{"ip": []string{"geoip:test"}, "outboundTag": "direct"},
			}},
		}
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		controller.HandleStart(response, httptest.NewRequest(http.MethodPost, "/node/xray/start", bytes.NewReader(body)))
		var result struct {
			Response struct {
				IsStarted bool
				Error     *string
			}
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || result.Response.IsStarted != step.wantStart ||
			(result.Response.Error == nil) != step.wantStart {
			t.Fatalf("unexpected start response for %s: %s", step.path, response.Body)
		}
		if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("geoip.dat after %s: %x, %v", step.path, got, err)
		}
		if !process.GetStatus().Up {
			t.Fatal("working core should be up")
		}
	}
}
