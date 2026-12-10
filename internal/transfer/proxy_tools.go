package transfer

import (
	"context"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// RegisterProxyTools exposes the adapter's tools through the main MCP.
// The daemon validates the adapter address as a literal loopback host and port.
func RegisterProxyTools(srv *server.MCPServer, adapterAddr, publicToken string, allowURLImport, allowLocalUploads bool) {
	endpoint := "http://" + adapterAddr + "/mcp"
	httpClient := backendHTTPClient()
	httpClient.Timeout = 4 * time.Minute
	forward := func(ctx context.Context, call mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		adapter, err := client.NewStreamableHttpClient(endpoint,
			transport.WithHTTPBasicClient(httpClient),
			transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + publicToken}),
		)
		if err != nil {
			return mcp.NewToolResultError("file transfer adapter unavailable"), nil
		}
		defer adapter.Close()
		if err := adapter.Start(ctx); err != nil {
			return mcp.NewToolResultError("file transfer adapter unavailable"), nil
		}
		initCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var init mcp.InitializeRequest
		init.Params.ProtocolVersion = "2025-11-25"
		init.Params.ClientInfo = mcp.Implementation{Name: "whatsapp-transfer-proxy", Version: "1"}
		_, err = adapter.Initialize(initCtx, init)
		cancel()
		if err != nil {
			return mcp.NewToolResultError("file transfer adapter unavailable"), nil
		}

		var request mcp.CallToolRequest
		request.Params.Name = call.Params.Name
		request.Params.Arguments = call.GetRawArguments()
		result, err := adapter.CallTool(ctx, request)
		if err != nil {
			return mcp.NewToolResultError("file transfer request interrupted; check WhatsApp before retrying a send"), nil
		}
		return result, nil
	}
	srv.AddTool(mediaLinkTool(), forward)
	if allowURLImport {
		srv.AddTool(urlImportDefinition(), forward)
	}
	if allowLocalUploads {
		srv.AddTool(prepareUploadDefinition(), forward)
		srv.AddTool(sendUploadDefinition(), forward)
	}
}
