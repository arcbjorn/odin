package model

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTranscribePostsMultipart(t *testing.T) {
	var gotAuth, gotModel, gotFile string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("multipart: %v", err)
		}
		gotModel = r.FormValue("model")
		f, hdr, err := r.FormFile("file")
		if err != nil {
			t.Errorf("file: %v", err)
		} else {
			b, _ := io.ReadAll(f)
			gotFile = hdr.Filename + ":" + string(b)
		}
		io.WriteString(w, `{"text":"  idea: cheap matcher test  "}`)
	}))
	defer srv.Close()

	tr, err := NewTranscriber(TranscriberConfig{URL: srv.URL, APIKey: "k", Model: "whisper-large-v3"})
	if err != nil {
		t.Fatal(err)
	}
	text, err := tr.Transcribe(context.Background(), []byte("OggS..."), "voice.ogg")
	if err != nil {
		t.Fatal(err)
	}
	if text != "idea: cheap matcher test" || gotAuth != "Bearer k" || gotModel != "whisper-large-v3" || gotFile != "voice.ogg:OggS..." {
		t.Fatalf("text=%q auth=%q model=%q file=%q", text, gotAuth, gotModel, gotFile)
	}
	if _, err := tr.Transcribe(context.Background(), nil, "x.ogg"); err == nil {
		t.Fatal("empty audio should fail")
	}
}

func TestTranscribeSurfacesHTTPErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"bad key"}}`)
	}))
	defer srv.Close()
	tr, _ := NewTranscriber(TranscriberConfig{URL: srv.URL, Model: "m"})
	_, err := tr.Transcribe(context.Background(), []byte("x"), "x.ogg")
	if err == nil || !strings.Contains(err.Error(), "http 401") {
		t.Fatalf("expected http 401 error, got %v", err)
	}
}
