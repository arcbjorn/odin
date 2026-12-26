package watchdog

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

type refusing struct{}

func (refusing) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection reset by peer")
}

func TestAFailedAlertDoesNotCarryTheToken(t *testing.T) {
	for _, token := range []string{"123456789:nobody-may-read", "nobody-may-read\x7f"} {
		w := &Watchdog{cfg: Config{Token: token}, http: &http.Client{Transport: refusing{}}}
		err := w.send(context.Background(), "down")
		if err == nil {
			t.Fatal("the alert was sent")
		}
		if strings.Contains(err.Error(), "nobody-may-read") {
			t.Error("the error carries the token")
		}
	}
}
