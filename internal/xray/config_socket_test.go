package xray

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestConfigSocketSeparatesActiveAndCandidate(t *testing.T) {
	source, err := newConfigSocket()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := source.close(); err != nil {
			t.Error(err)
		}
	})
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", source.address)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: time.Second}
	check := func(path string, status int, body string) {
		t.Helper()
		resp, err := client.Get("http://xray" + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status || string(data) != body {
			t.Fatalf("GET %s: status=%d body=%q error=%v", path, resp.StatusCode, data, err)
		}
	}

	check(activeCoreConfig, http.StatusNotFound, "")
	source.setActive([]byte(`{"active":true}`))
	source.setCandidate([]byte(`{"candidate":true}`))
	check(activeCoreConfig, http.StatusOK, `{"active":true}`)
	check(candidateCoreConfig, http.StatusOK, `{"candidate":true}`)
	source.setCandidate(nil)
	check(candidateCoreConfig, http.StatusNotFound, "")
	check(activeCoreConfig, http.StatusOK, `{"active":true}`)
}
