package transfer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/sealjay/mcp-whatsapp/internal/client"
)

func TestLocalUploadGoesFromMCPThroughThePrivateSendBackend(t *testing.T) {
	const file = "%PDF-1.7 synthetic test attachment"
	const recipient = "447700000001"
	var sends atomic.Int32
	stageRoot := t.TempDir()
	testClient := backendTestClient{admit: func(_ context.Context, opts client.SendMediaOptions, markRead bool) (client.AdmittedTransferSend, error) {
		if opts.Recipient != recipient || opts.Caption != "sample" || markRead {
			t.Errorf("incorrect send options: %+v, mark read %v", opts, markRead)
		}
		return client.AdmittedTransferSend{
			Valid: func() bool { return true },
			Send: func(_ context.Context, path string) client.SendResult {
				sends.Add(1)
				data, err := os.ReadFile(path)
				if err != nil || string(data) != file || filepath.Base(path) != "example.pdf" {
					t.Errorf("incorrect private attachment: %q, %q, %v", path, data, err)
				}
				return client.SendResult{Success: true, ID: "sent-fake-attachment"}
			},
		}, nil
	}}
	private := httptest.NewServer(NewBackend(testClient, testBackendToken, stageRoot, true))
	t.Cleanup(private.Close)
	adapterHandler, err := NewAdapter(AdapterConfig{
		Origin: testOrigin, PublicToken: testPublicToken, BackendURL: private.URL, BackendToken: testBackendToken,
		Version: "test", AllowSend: true, EnableLocalUploads: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	adapterServer := httptest.NewServer(adapterHandler)
	t.Cleanup(adapterServer.Close)
	main := server.NewMCPServer("whatsapp", "test", server.WithToolCapabilities(false))
	RegisterProxyTools(main, strings.TrimPrefix(adapterServer.URL, "http://"), testPublicToken, false, true)
	mcpHandler := server.NewStreamableHTTPServer(main, server.WithStateLess(true))
	if tools := callAdapter(t, mcpHandler, "tools/list", nil).Tools; len(tools) != 3 {
		t.Fatalf("discovered %+v, want media link and both local upload tools", tools)
	}
	call := func(name string, args any) adapterMCPResult {
		t.Helper()
		return callAdapter(t, mcpHandler, "tools/call", map[string]any{"name": name, "arguments": args})
	}
	type grant struct {
		ID      string    `json:"upload_id"`
		URL     string    `json:"upload_url"`
		Token   string    `json:"upload_token"`
		Expires time.Time `json:"expires_at"`
	}
	prepare := func() grant {
		t.Helper()
		result := call(prepareUploadTool, prepareUploadRequest{Filename: "example.pdf", Size: int64(len(file))})
		var g grant
		if result.IsError || len(result.Content) != 1 {
			t.Fatalf("upload preparation failed: %+v", result)
		}
		if err := json.Unmarshal([]byte(result.Content[0].Text), &g); err != nil || !validTransferID(g.ID) ||
			g.URL != testOrigin+localUploadPath+"/"+g.ID || g.Token == g.ID || !validTransferID(g.Token) ||
			time.Until(g.Expires) <= 0 || time.Until(g.Expires) > GrantTTL {
			t.Fatalf("invalid upload preparation result: %+v (%v)", g, err)
		}
		return g
	}
	upload := func(method string, g grant, token, body string, status int) {
		t.Helper()
		target, err := url.Parse(g.URL)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(method, target.Path, strings.NewReader(body))
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		adapterHandler.ServeHTTP(response, request)
		if response.Code != status || (method == http.MethodGet && strings.Contains(response.Body.String(), file)) {
			t.Fatalf("%s returned %d, want %d", method, response.Code, status)
		}
	}

	g := prepare()
	args := sendUploadRequest{ID: g.ID, ImportRequest: ImportRequest{Recipient: recipient, Caption: "sample"}}
	if result := call(sendUploadTool, args); !result.IsError {
		t.Fatalf("sent before receiving any bytes: %+v", result)
	}
	upload(http.MethodPut, g, "", file, http.StatusNotFound)
	upload(http.MethodPut, g, testPublicToken, file, http.StatusNotFound)
	upload(http.MethodPut, g, g.Token, "truncated", http.StatusBadRequest)
	upload(http.MethodPut, g, g.Token, file, http.StatusNoContent)
	upload(http.MethodPut, g, g.Token, file, http.StatusNotFound)
	upload(http.MethodGet, g, g.Token, "", http.StatusNotFound)
	if sends.Load() != 0 {
		t.Fatal("an upload sent the attachment before the explicit send call")
	}

	result := call(sendUploadTool, args)
	if result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, "sent-fake-attachment") {
		t.Fatalf("send failed: %+v", result)
	}
	if result := call(sendUploadTool, args); !result.IsError || sends.Load() != 1 {
		t.Fatalf("private upload used more than once: %+v", result)
	}
	if entries, err := os.ReadDir(stageRoot); err != nil || len(entries) != 0 {
		t.Fatalf("the private backend left a staged attachment: %v, %v", entries, err)
	}

	expired := prepare()
	uploads := adapterHandler.(*adapter).uploads
	uploads.mu.Lock()
	uploads.pending[expired.ID].expires = time.Now().Add(-time.Second)
	uploads.mu.Unlock()
	upload(http.MethodPut, expired, expired.Token, file, http.StatusNotFound)
}
