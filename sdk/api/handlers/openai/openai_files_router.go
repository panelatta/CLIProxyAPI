package openai

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
)

// filesRouterPeekBytes bounds how much of a multipart body is inspected to
// classify the uploaded file. It only has to cover the leading form fields,
// the file part headers and the first bytes of the file.
const filesRouterPeekBytes = 64 << 10

// localUploadedFileIDPrefix marks IDs issued by the local uploaded-file store.
const localUploadedFileIDPrefix = "file_cpa_"

// OpenAIFilesRouter serves the single /v1/files surface shared by two stores:
// the local uploaded-file store (Open WebUI text and PDF attachments, expanded
// into model input on later requests) and upstream's opt-in Codex MP4 staging
// (multimedia.codex-video). MP4 uploads go to the video store when it is
// enabled; everything else keeps the local store's behaviour.
type OpenAIFilesRouter struct {
	files     *OpenAIFilesAPIHandler
	responses *OpenAIResponsesAPIHandler
}

// NewOpenAIFilesRouter builds the /v1/files dispatcher.
func NewOpenAIFilesRouter(files *OpenAIFilesAPIHandler, responses *OpenAIResponsesAPIHandler) *OpenAIFilesRouter {
	return &OpenAIFilesRouter{files: files, responses: responses}
}

func (r *OpenAIFilesRouter) videoEnabled() bool {
	return r != nil && r.responses != nil && r.responses.videoEnabled()
}

// Upload handles POST /v1/files.
func (r *OpenAIFilesRouter) Upload(c *gin.Context) {
	if r.videoEnabled() && peekMultipartUploadIsMP4(c.Request) {
		r.responses.UploadVideo(c)
		return
	}
	r.files.Create(c)
}

// Get handles GET /v1/files/:file_id. Only the local store supports retrieval.
func (r *OpenAIFilesRouter) Get(c *gin.Context) {
	r.files.Get(c)
}

// Delete handles DELETE /v1/files/:file_id.
func (r *OpenAIFilesRouter) Delete(c *gin.Context) {
	id := strings.TrimSpace(c.Param("file_id"))
	if r.videoEnabled() && !strings.HasPrefix(id, localUploadedFileIDPrefix) {
		r.responses.DeleteVideo(c)
		return
	}
	r.files.Delete(c)
}

// fileIDParam reads the file ID path parameter under either route spelling.
func fileIDParam(c *gin.Context) string {
	if id := c.Param("file_id"); id != "" {
		return id
	}
	return c.Param("id")
}

// peekMultipartUploadIsMP4 inspects the start of a multipart upload without
// consuming it: the request body is replaced by the peeked bytes followed by
// the unread remainder, so the selected handler still sees the whole stream.
func peekMultipartUploadIsMP4(req *http.Request) bool {
	if req == nil || req.Body == nil {
		return false
	}
	mediaType, params, errMedia := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if errMedia != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return false
	}
	original := req.Body
	peek := make([]byte, filesRouterPeekBytes)
	n, errRead := io.ReadFull(original, peek)
	peek = peek[:n]
	req.Body = &replayedBody{Reader: io.MultiReader(bytes.NewReader(peek), original), closer: original}
	if errRead != nil && !errors.Is(errRead, io.EOF) && !errors.Is(errRead, io.ErrUnexpectedEOF) {
		return false
	}

	mr := multipart.NewReader(bytes.NewReader(peek), params["boundary"])
	for {
		part, errPart := mr.NextPart()
		if errPart != nil {
			return false
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		head := make([]byte, 512)
		m, _ := io.ReadFull(part, head)
		return uploadLooksLikeMP4(part.Header.Get("Content-Type"), part.FileName(), head[:m])
	}
}

func uploadLooksLikeMP4(contentType, filename string, head []byte) bool {
	if parsed, _, errParse := mime.ParseMediaType(strings.TrimSpace(contentType)); errParse == nil && strings.EqualFold(parsed, "video/mp4") {
		return true
	}
	if strings.EqualFold(filepath.Ext(filename), ".mp4") {
		return true
	}
	return len(head) > 0 && http.DetectContentType(head) == "video/mp4"
}

type replayedBody struct {
	io.Reader
	closer io.Closer
}

func (b *replayedBody) Close() error {
	return b.closer.Close()
}
