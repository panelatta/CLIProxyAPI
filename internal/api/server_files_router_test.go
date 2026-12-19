package api

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func filesRouterTestMP4() []byte {
	box := func(name, body string) string {
		return string([]byte{0, 0, 0, byte(len(body) + 8)}) + name + body
	}
	handler := box("hdlr", strings.Repeat("\x00", 8)+"vide")
	return []byte(box("ftyp", "isom\x00\x00\x02\x00isommp42") + box("moov", box("trak", box("mdia", handler))) + box("mdat", "X"))
}

func filesRouterUploadBody(t *testing.T, filename, contentType string, data []byte) (*bytes.Buffer, string) {
	t.Helper()
	var b bytes.Buffer
	form := multipart.NewWriter(&b)
	if err := form.WriteField("purpose", "user_data"); err != nil {
		t.Fatal(err)
	}
	header := make(map[string][]string)
	header["Content-Disposition"] = []string{`form-data; name="file"; filename="` + filename + `"`}
	header["Content-Type"] = []string{contentType}
	part, err := form.CreatePart(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	return &b, form.FormDataContentType()
}

func filesRouterServer(t *testing.T, video bool) *Server {
	t.Helper()
	raw := "config-version: 8\n"
	if video {
		raw += "multimedia:\n  codex-video: true\n"
	}
	cfg, err := config.ParseConfigBytes([]byte(raw))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	cfg.APIKeys = []string{"files-router-key"}
	return newTestServerWithConfig(t, cfg)
}

func filesRouterDo(t *testing.T, s *Server, method, path, contentType string, body *bytes.Buffer) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, path, body)
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("Authorization", "Bearer files-router-key")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, req)
	return w
}

func TestFilesRouterSendsMP4ToVideoStoreAndTextToLocalStore(t *testing.T) {
	s := filesRouterServer(t, true)

	// Open WebUI style filename: the URL query survives in the multipart name.
	body, ct := filesRouterUploadBody(t, "clip.mp4?sign=abc&t=1video.mp4", "video/mp4", filesRouterTestMP4())
	w := filesRouterDo(t, s, http.MethodPost, "/v1/files", ct, body)
	if w.Code != http.StatusOK {
		t.Fatalf("mp4 upload: status %d body=%s", w.Code, w.Body.String())
	}
	videoID := ojson.Get(w.Body.String(), "id").String()
	if !strings.HasPrefix(videoID, "file-") {
		t.Fatalf("mp4 upload id = %q, want video store id", videoID)
	}

	body, ct = filesRouterUploadBody(t, "notes.txt", "text/plain", []byte("hello from a text attachment"))
	w = filesRouterDo(t, s, http.MethodPost, "/v1/files", ct, body)
	if w.Code != http.StatusOK {
		t.Fatalf("text upload: status %d body=%s", w.Code, w.Body.String())
	}
	textID := ojson.Get(w.Body.String(), "id").String()
	if !strings.HasPrefix(textID, "file_cpa_") {
		t.Fatalf("text upload id = %q, want local store id", textID)
	}

	if w = filesRouterDo(t, s, http.MethodGet, "/v1/files/"+textID, "", nil); w.Code != http.StatusOK {
		t.Fatalf("get local file: status %d body=%s", w.Code, w.Body.String())
	}
	if w = filesRouterDo(t, s, http.MethodDelete, "/v1/files/"+textID, "", nil); w.Code != http.StatusOK {
		t.Fatalf("delete local file: status %d body=%s", w.Code, w.Body.String())
	}
	if w = filesRouterDo(t, s, http.MethodDelete, "/v1/files/"+videoID, "", nil); w.Code != http.StatusOK {
		t.Fatalf("delete video file: status %d body=%s", w.Code, w.Body.String())
	}
	if w = filesRouterDo(t, s, http.MethodDelete, "/v1/files/"+videoID, "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("second delete of video file: status %d body=%s", w.Code, w.Body.String())
	}
}

func TestFilesRouterKeepsLocalBehaviourWhenVideoDisabled(t *testing.T) {
	s := filesRouterServer(t, false)

	body, ct := filesRouterUploadBody(t, "clip.mp4", "video/mp4", filesRouterTestMP4())
	w := filesRouterDo(t, s, http.MethodPost, "/v1/files", ct, body)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unsupported file type") {
		t.Fatalf("mp4 upload without codex-video: status %d body=%s", w.Code, w.Body.String())
	}

	body, ct = filesRouterUploadBody(t, "notes.txt", "text/plain", []byte("text"))
	w = filesRouterDo(t, s, http.MethodPost, "/v1/files", ct, body)
	if w.Code != http.StatusOK || !strings.HasPrefix(ojson.Get(w.Body.String(), "id").String(), "file_cpa_") {
		t.Fatalf("text upload without codex-video: status %d body=%s", w.Code, w.Body.String())
	}
}
