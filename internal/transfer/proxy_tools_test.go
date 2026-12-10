package transfer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
)

func TestProxyToolsUseTheTransferAdapter(t *testing.T) {
	a := makeTestAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		var target MediaRequest
		err := json.NewDecoder(r.Body).Decode(&target)
		if r.Method != http.MethodPost || r.URL.Path != MediaPath || err != nil ||
			target.ChatJID != "123@s.whatsapp.net" || target.MessageID != "test-file" {
			t.Errorf("unexpected backend request: %s %s: %+v (%v)", r.Method, r.URL.Path, target, err)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(MediaGrant{
			ID: transferID(), Filename: "example.txt", Size: 12, ExpiresAt: time.Now().Add(GrantTTL),
		})
	}, true, "source.example.com")
	adapter := httptest.NewServer(a)
	t.Cleanup(adapter.Close)
	adapterAddr := strings.TrimPrefix(adapter.URL, "http://")

	main := server.NewMCPServer("whatsapp", "test", server.WithToolCapabilities(false))
	RegisterProxyTools(main, adapterAddr, testPublicToken, true, false)
	handler := server.NewStreamableHTTPServer(main, server.WithStateLess(true))
	if tools := callAdapter(t, handler, "tools/list", nil).Tools; len(tools) != 2 {
		t.Fatalf("main server listed %+v, want both transfer tools", tools)
	}
	link := callAdapter(t, handler, "tools/call", map[string]any{
		"name": "create_media_link", "arguments": MediaRequest{ChatJID: "123@s.whatsapp.net", MessageID: "test-file"},
	})
	if link.IsError || len(link.Content) != 1 || !strings.Contains(link.Content[0].Text, testOrigin+MediaPath+"/") {
		t.Fatalf("main server did not return the adapter's link: %+v", link)
	}
	send := callAdapter(t, handler, "tools/call", map[string]any{
		"name": urlImportTool, "arguments": urlImportRequest{
			ImportRequest: ImportRequest{Recipient: "1234567890"},
			SourceURL:     "https://unapproved.example.com/example.txt",
		},
	})
	if !send.IsError || len(send.Content) != 1 || !strings.Contains(send.Content[0].Text, "configured allowlist") {
		t.Fatalf("main server did not return the adapter's source rejection: %+v", send)
	}

	readOnly := server.NewMCPServer("whatsapp", "test", server.WithToolCapabilities(false))
	RegisterProxyTools(readOnly, adapterAddr, testPublicToken, false, false)
	if tools := readOnly.ListTools(); len(tools) != 1 || tools["create_media_link"] == nil {
		t.Fatalf("read-only main server did not restrict its file tools: %+v", tools)
	}
}
