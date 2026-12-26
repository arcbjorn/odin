package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const secretToken = "123456789:a-token-nobody-may-read"

// Every request that fails is logged by somebody, and Telegram's addresses carry
// the token. No kind of failure may bring it along.
func TestNoErrorCarriesTheToken(t *testing.T) {
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getFile") {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"voice/1.oga"}}`))
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer cut.Close()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	for name, c := range map[string]struct {
		ctx  context.Context
		base string
	}{
		"the connection is cut":  {context.Background(), cut.URL},
		"nobody listens":         {context.Background(), "http://127.0.0.1:1"},
		"cancelled":              {cancelled, cut.URL},
		"not an address at all":  {context.Background(), "http://bad host\x7f"},
		"an unsupported address": {context.Background(), "nothing://here"},
	} {
		g := newRawGateway(t, cut)
		g.token, g.baseURL = secretToken, c.base
		_, called := g.call(c.ctx, "sendMessage", url.Values{})
		_, fetched := g.downloadFile(c.ctx, "1")
		for what, err := range map[string]error{"call": called, "download": fetched} {
			if err == nil {
				t.Errorf("%s: %s did not fail", name, what)
				continue
			}
			if strings.Contains(err.Error(), "nobody-may-read") {
				t.Errorf("%s: the error of %s carries the token", name, what)
			}
			if name == "cancelled" && !errors.Is(err, context.Canceled) {
				t.Errorf("%s: the cause of %s is lost: %v", name, what, err)
			}
		}
	}
}
