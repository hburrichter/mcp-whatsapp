package transfer

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/sealjay/mcp-whatsapp/internal/security"
)

const (
	localUploadPath   = "/file-upload"
	prepareUploadTool = "prepare_file_upload"
	sendUploadTool    = "send_uploaded_file"
	maxPendingUploads = 8
	maxPendingBytes   = 2 * MaxImportBytes
)

type localUploads struct {
	mu      sync.Mutex
	pending map[string]*localUpload
}

type localUpload struct {
	filename string
	size     int64
	token    string
	expires  time.Time
	timer    *time.Timer
	busy     bool
	data     []byte
}

type prepareUploadRequest struct {
	Filename string `json:"filename"`
	Size     int64  `json:"size_bytes"`
}

type sendUploadRequest struct {
	ImportRequest
	ID string `json:"upload_id"`
}

func prepareUploadDefinition() mcp.Tool {
	return mcp.NewTool(prepareUploadTool,
		mcp.WithDescription("Stage a file from your own computer so you can send it on WhatsApp. It returns an upload_id, an HTTPS upload_url, a one-use upload_token, and an expiry. In your computer's shell, PUT the original file bytes to that URL (curl --upload-file) with the upload_token as an Authorization: Bearer header. Keep the token out of chat messages. The file has no downloadable URL. After the server returns HTTP 204, use send_uploaded_file with the upload_id and the intended WhatsApp recipient. This tool does not send anything."),
		mcp.WithString("filename", mcp.Required(), mcp.Description("base filename including extension, without a directory path")),
		mcp.WithInteger("size_bytes", mcp.Required(), mcp.Min(1), mcp.Max(MaxImportBytes), mcp.Description("exact size of the file in bytes, obtained from the filesystem")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	)
}

func sendUploadDefinition() mcp.Tool {
	return mcp.NewTool(sendUploadTool,
		mcp.WithDescription("Send a completed private upload from prepare_file_upload to a WhatsApp chat. Use only after the upload returned HTTP 204. The upload is consumed once a send is attempted. If interrupted after dispatch, check WhatsApp before trying again."),
		mcp.WithString("upload_id", mcp.Required(), mcp.Description("the ID from prepare_file_upload (not the upload_token)")),
		mcp.WithString("recipient", mcp.Required(), mcp.Description("phone digits in E.164 without a + prefix, spaces or punctuation, or an individual or group WhatsApp JID")),
		mcp.WithString("caption", mcp.Description("optional caption for images, videos or documents")),
		mcp.WithBoolean("view_once", mcp.DefaultBool(false), mcp.Description("mark image, video or audio as view-once, default false")),
		mcp.WithBoolean("mark_chat_read", mcp.DefaultBool(false), mcp.Description("acknowledge recent incoming messages after a successful send, default false")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	)
}

func (a *adapter) prepareUpload(_ context.Context, _ mcp.CallToolRequest, req prepareUploadRequest) (*mcp.CallToolResult, error) {
	filename := security.SafeFilenameOr(req.Filename, "")
	if filename == "" || len(filename) > 255 || !utf8.ValidString(filename) {
		return mcp.NewToolResultError("provide a valid filename of at most 255 bytes"), nil
	}
	if req.Size < 1 || req.Size > MaxImportBytes {
		return mcp.NewToolResultError("provide the exact file size in bytes, between 1 byte and 32 MiB"), nil
	}

	uploads := a.uploads
	uploads.mu.Lock()
	defer uploads.mu.Unlock()
	var reserved int64
	for _, pending := range uploads.pending {
		reserved += pending.size
	}
	if len(uploads.pending) >= maxPendingUploads || reserved+req.Size > maxPendingBytes {
		return mcp.NewToolResultError("private upload capacity is full; send an existing upload or wait for it to expire"), nil
	}

	id, token := transferID(), transferID()
	upload := &localUpload{filename: filename, size: req.Size, token: token, expires: time.Now().Add(GrantTTL)}
	uploads.pending[id] = upload
	upload.timer = time.AfterFunc(GrantTTL, func() {
		uploads.mu.Lock()
		defer uploads.mu.Unlock()
		if pending := uploads.pending[id]; pending != nil && !pending.busy {
			uploads.remove(id, pending)
		}
	})
	target := *a.origin
	target.Path = localUploadPath + "/" + id
	return mcp.NewToolResultJSON(struct {
		ID      string    `json:"upload_id"`
		URL     string    `json:"upload_url"`
		Token   string    `json:"upload_token"`
		Expires time.Time `json:"expires_at"`
	}{ID: id, URL: target.String(), Token: token, Expires: upload.expires})
}

func (a *adapter) receiveUpload(w http.ResponseWriter, r *http.Request, id string) {
	uploads := a.uploads
	uploads.mu.Lock()
	upload := uploads.pending[id]
	if upload == nil || upload.busy || upload.token == "" || !time.Now().Before(upload.expires) ||
		len(r.Header.Values("Authorization")) != 1 || !validBearer(r, upload.token) {
		uploads.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if r.ContentLength != upload.size {
		uploads.mu.Unlock()
		http.Error(w, "upload Content-Length must match the reserved size", http.StatusBadRequest)
		return
	}
	upload.busy = true
	upload.token = ""
	uploads.mu.Unlock()

	data := make([]byte, upload.size)
	_, err := io.ReadFull(r.Body, data)
	uploads.mu.Lock()
	if err != nil || r.Context().Err() != nil || !time.Now().Before(upload.expires) {
		uploads.remove(id, upload)
		uploads.mu.Unlock()
		http.Error(w, "upload incomplete or expired; prepare a new upload", http.StatusBadRequest)
		return
	}
	upload.data = data
	upload.busy = false
	uploads.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (a *adapter) sendUploadedFile(ctx context.Context, _ mcp.CallToolRequest, req sendUploadRequest) (*mcp.CallToolResult, error) {
	if !validTransferID(req.ID) || req.Recipient == "" {
		return mcp.NewToolResultError("a valid upload_id and recipient are required"), nil
	}
	select {
	case a.imports <- struct{}{}:
		defer func() { <-a.imports }()
	default:
		return mcp.NewToolResultError("two imports are already running; try again when one finishes"), nil
	}

	uploads := a.uploads
	uploads.mu.Lock()
	upload := uploads.pending[req.ID]
	if upload == nil || upload.busy || upload.data == nil || !time.Now().Before(upload.expires) {
		uploads.mu.Unlock()
		return mcp.NewToolResultError("the private upload is incomplete, expired, busy or already used"), nil
	}
	upload.busy = true
	uploads.mu.Unlock()

	dispatched := false
	defer func() {
		uploads.mu.Lock()
		defer uploads.mu.Unlock()
		if dispatched || !time.Now().Before(upload.expires) {
			uploads.remove(req.ID, upload)
		} else {
			upload.busy = false
		}
	}()

	admission, err := a.admit(ctx, req.ImportRequest)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if !time.Now().Before(upload.expires) {
		return mcp.NewToolResultError("the private upload expired before the send started"), nil
	}

	dispatched = true
	return a.sendAttachment(ctx, admission, bytes.NewReader(upload.data), upload.filename)
}

// remove is called with mu held.
func (uploads *localUploads) remove(id string, upload *localUpload) {
	upload.timer.Stop()
	delete(uploads.pending, id)
}
