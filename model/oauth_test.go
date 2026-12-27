package model

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOAuthRefreshRotatesTokenAndForwardsHeaders(t *testing.T) {
	path := t.TempDir() + "/provider.json"
	if err := writeToken(path, &OAuthToken{
		AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	source := NewOAuthSource(OAuthConfig{
		Path: path, ClientID: "client", TokenURL: "https://auth.test/token",
		Headers: map[string]string{"User-Agent": "provider-client/1"},
	})
	source.http = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("User-Agent") != "provider-client/1" {
			t.Fatalf("user-agent = %q", req.Header.Get("User-Agent"))
		}
		raw, _ := url.QueryUnescape(readBody(t, req))
		if !strings.Contains(raw, "refresh_token=old-refresh") || !strings.Contains(raw, "client_id=client") {
			t.Fatalf("form = %q", raw)
		}
		return jsonResponse(http.StatusOK, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`), nil
	})}

	got, err := source.Token(context.Background())
	if err != nil || got != "new-access" {
		t.Fatalf("token=%q err=%v", got, err)
	}
	raw, err := readToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if raw.RefreshToken != "new-refresh" || raw.LastRefresh.IsZero() {
		t.Fatalf("persisted token = %+v", raw)
	}
}

func TestOAuthRecoverUsesTokenRotatedByAnotherProcess(t *testing.T) {
	path := t.TempDir() + "/provider.json"
	if err := writeToken(path, &OAuthToken{
		AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	source := NewOAuthSource(OAuthConfig{
		Path: path, ClientID: "client", TokenURL: "https://auth.test/token",
	})
	source.cached = &OAuthToken{AccessToken: "old-access", RefreshToken: "old-refresh"}
	source.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("recovery should use the durable token without refreshing")
		return nil, nil
	})}

	got, retry, err := source.Recover(context.Background(), http.StatusUnauthorized, "old-access")
	if err != nil || !retry || got != "new-access" {
		t.Fatalf("token=%q retry=%t err=%v", got, retry, err)
	}
}

func TestOAuthRecoverForceRefreshesRejectedToken(t *testing.T) {
	path := t.TempDir() + "/provider.json"
	if err := writeToken(path, &OAuthToken{
		AccessToken: "rejected", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	source := NewOAuthSource(OAuthConfig{
		Path: path, ClientID: "client", TokenURL: "https://auth.test/token",
	})
	source.http = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, _ := url.QueryUnescape(readBody(t, req))
		if !strings.Contains(raw, "refresh_token=old-refresh") {
			t.Fatalf("form = %q", raw)
		}
		return jsonResponse(http.StatusOK, `{"access_token":"replacement","refresh_token":"new-refresh","expires_in":3600}`), nil
	})}

	got, retry, err := source.Recover(context.Background(), http.StatusUnauthorized, "rejected")
	if err != nil || !retry || got != "replacement" {
		t.Fatalf("token=%q retry=%t err=%v", got, retry, err)
	}
	persisted, err := readToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.AccessToken != "replacement" || persisted.RefreshToken != "new-refresh" {
		t.Fatalf("persisted token = %+v", persisted)
	}
}

func readBody(t *testing.T, req *http.Request) string {
	t.Helper()
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The provider replaces the refresh token before the answer arrives. If nobody keeps the new one,
// because the request was given up or the disk is full, the login is lost.
func TestARenewedLoginIsNotLost(t *testing.T) {
	start := func(t *testing.T) (*OAuthSource, *int) {
		path := t.TempDir() + "/provider.json"
		if err := writeToken(path, &OAuthToken{AccessToken: "old", RefreshToken: "refresh-1", ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		source, asked := NewOAuthSource(OAuthConfig{Path: path, ClientID: "client", TokenURL: "https://auth.test/token"}), 0
		source.http = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			asked++
			return jsonResponse(http.StatusOK, `{"access_token":"new","refresh_token":"refresh-2","expires_in":3600}`), nil
		})}
		return source, &asked
	}

	source, _ := start(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := source.Token(ctx); err != nil {
		t.Fatal(err)
	}
	if stored, err := readToken(source.path); err != nil || stored.RefreshToken != "refresh-2" {
		t.Errorf("the request was given up: %+v, %v", stored, err)
	}

	// The directory cannot be written to. What is on disk is a refresh token that was redeemed.
	source, asked := start(t)
	dir := filepath.Dir(source.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if os.Getuid() == 0 {
		t.Skip("root can always write")
	}
	unlocked := func() (*OAuthToken, error) { source.mu.Lock(); defer source.mu.Unlock(); return source.stored() }
	old, err := unlocked()
	if err != nil {
		t.Fatal(err)
	}
	if renewed, err := source.renew(context.Background(), old); err != nil || renewed.AccessToken != "new" || *asked != 1 {
		t.Fatalf("%+v after %d renewals, %v", renewed, *asked, err)
	}
	if tok, err := unlocked(); err != nil || tok.RefreshToken != "refresh-2" {
		t.Errorf("the next renewal would use %+v, %v", tok, err)
	}
	// And once more: on disk is still the first one.
	if _, err := source.renew(context.Background(), &OAuthToken{RefreshToken: "refresh-2"}); err != nil {
		t.Fatal(err)
	}
	if tok, err := unlocked(); err != nil || tok != source.cached {
		t.Errorf("after two failures it would use %+v, %v", tok, err)
	}
	// There is space again.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := unlocked(); err != nil {
		t.Fatal(err)
	}
	if onDisk, err := readToken(source.path); err != nil || onDisk.RefreshToken != "refresh-2" {
		t.Errorf("on disk is %+v, %v", onDisk, err)
	}

	// A new login by the user counts more than what could not be stored.
	source.unsaved = &unsavedToken{token: &OAuthToken{RefreshToken: "refresh-3"}, onDisk: "refresh-1"}
	if tok, err := unlocked(); err != nil || tok.RefreshToken != "refresh-2" {
		t.Errorf("%+v, %v", tok, err)
	}
}

func TestTheReasonOfARefusedRenewal(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":"invalid_grant"}`:                            "invalid_grant",
		`{"error":"invalid_grant","error_description":"gone"}`: "gone",
		`{"error":{"message":"already used","code":"reused"}}`: "already used",
		`{"error":{"code":"refresh_token_reused"}}`:            "refresh_token_reused",
	} {
		source := NewOAuthSource(OAuthConfig{Path: t.TempDir() + "/p.json", TokenURL: "https://auth.test/token"})
		source.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusUnauthorized, body), nil
		})}
		if _, err := source.refresh(context.Background(), "r"); err == nil || !strings.Contains(err.Error(), ": "+want+":") {
			t.Errorf("%s: %v", body, err)
		}
	}
}
