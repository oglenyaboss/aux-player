package license

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/oglenyaboss/aux-player/internal/config"
)

type stubTransport func(*http.Request) (*http.Response, error)

func (f stubTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func stubClient(body string) *Client {
	cfg := &config.Config{AppleDeveloperToken: "dev", AppleUserToken: "user"}
	hc := &http.Client{Transport: stubTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})}
	return NewClientWithHTTPClient(cfg, hc)
}

func TestFetchPlaybackInfo_Explicit3082(t *testing.T) {
	c := stubClient(`{"failureType":"3082","customerMessage":"PRIVATE"}`)
	_, err := c.FetchPlaybackInfo(context.Background(), "song-1", true)
	if err == nil {
		t.Fatal("want error for explicit-restricted track")
	}
	if !errors.Is(err, ErrTrackUnavailable) {
		t.Errorf("err %v must wrap ErrTrackUnavailable", err)
	}
	if !errors.Is(err, ErrExplicitRestricted) {
		t.Errorf("err %v must wrap ErrExplicitRestricted", err)
	}
	if !strings.Contains(err.Error(), "3082") || !strings.Contains(err.Error(), "explicit") {
		t.Errorf("err %q must mention 3082 and explicit", err)
	}
	if strings.Contains(err.Error(), "PRIVATE") {
		t.Errorf("err %q must not leak customerMessage", err)
	}
}

func TestFetchPlaybackInfo_GenericUnavailable(t *testing.T) {
	for _, body := range []string{
		`{"songList":[]}`,
		`{"failureType":"9999","customerMessage":"PRIVATE"}`,
		`{"failureType":3082,"customerMessage":"PRIVATE"}`,
		`{"failureType":9999,"customerMessage":"PRIVATE"}`,
	} {
		c := stubClient(body)
		_, err := c.FetchPlaybackInfo(context.Background(), "song-1", true)
		if err == nil {
			t.Fatalf("body %s: want error", body)
		}
		if !errors.Is(err, ErrTrackUnavailable) {
			t.Errorf("body %s: err %v must wrap ErrTrackUnavailable", body, err)
		}
		if errors.Is(err, ErrExplicitRestricted) {
			t.Errorf("body %s: err %v must not be explicit-restricted", body, err)
		}
		if strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("body %s: err %q must not leak customerMessage", body, err)
		}
	}
}
