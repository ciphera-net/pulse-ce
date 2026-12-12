package sitepicture

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// runnerAnswering serves /picture as the picture runner does, with answer(call) deciding each reply.
func runnerAnswering(t *testing.T, answer func(call int, w http.ResponseWriter)) (*Runner, *int32, *[]string) {
	t.Helper()
	var calls int32
	var urls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(atomic.AddInt32(&calls, 1))
		if r.URL.Path != "/picture" || r.Method != http.MethodPost {
			t.Errorf("asked %s %s, want POST /picture", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer the-token" {
			t.Errorf("Authorization = %q, want the picture runner's own token", got)
		}
		var body struct {
			URL string `json:"url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		urls = append(urls, body.URL)
		answer(n, w)
	}))
	t.Cleanup(srv.Close)
	r := NewRunner(srv.URL+"/", "the-token")
	r.backoff = 10 * time.Millisecond
	return r, &calls, &urls
}

func pictureAnswer(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"picture": map[string]any{
		"data": base64.StdEncoding.EncodeToString(data), "width": 1280, "height": 800, "status": status,
	}})
}

// The runner's screenshot comes back in WebP's simple form: the frame alone, never the bytes as the runner sent them.
func TestDrawAnswersThePictureTheRunnerDrewInTheSimpleForm(t *testing.T) {
	r, _, urls := runnerAnswering(t, func(_ int, w http.ResponseWriter) { pictureAnswer(w, 200, chromePic) })
	got, err := r.Draw(context.Background(), "https://example.com/")
	if err != nil || !bytes.Equal(got, simplePic) {
		t.Fatalf("Draw = %d bytes, %v; want the simple form's %d bytes", len(got), err, len(simplePic))
	}
	if len(*urls) != 1 || (*urls)[0] != "https://example.com/" {
		t.Errorf("the runner was asked %v, want [https://example.com/]", *urls)
	}
	// * A runner that already answers the simple form is answered the same bytes.
	r, _, _ = runnerAnswering(t, func(_ int, w http.ResponseWriter) { pictureAnswer(w, 200, simplePic) })
	if got, err := r.Draw(context.Background(), "https://example.com/"); err != nil || !bytes.Equal(got, simplePic) {
		t.Errorf("the simple form: %d bytes, %v; want itself", len(got), err)
	}
}

// A bot wall, a 404 or an error page draws a page that is not the person's site: never kept.
func TestDrawRefusesAPageThatDidNotAnswer2xx(t *testing.T) {
	for _, status := range []int{0, 199, 301, 403, 404, 500, 503} {
		r, _, _ := runnerAnswering(t, func(_ int, w http.ResponseWriter) { pictureAnswer(w, status, chromePic) })
		if _, err := r.Draw(context.Background(), "https://example.com/"); !errors.Is(err, ErrNotAPage) {
			t.Errorf("status %d: err = %v, want ErrNotAPage", status, err)
		}
	}
	for _, status := range []int{200, 204, 299} {
		r, _, _ := runnerAnswering(t, func(_ int, w http.ResponseWriter) { pictureAnswer(w, status, chromePic) })
		if _, err := r.Draw(context.Background(), "https://example.com/"); err != nil {
			t.Errorf("status %d: err = %v, want a picture", status, err)
		}
	}
}

func TestDrawRefusesWhatIsNotAPictureThatCanBeKept(t *testing.T) {
	// The simple form of a frame of n bytes is 20 + n bytes, so this frame makes a picture of exactly the limit.
	atTheLimit := vp8Frame(MaxPictureBytes-30, 1)
	cases := map[string]func(w http.ResponseWriter){
		"a PNG": func(w http.ResponseWriter) {
			pictureAnswer(w, 200, append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 20)...))
		},
		// The shape check runs on the runner's answer (webp.go): a lossless picture or an extra chunk is refused.
		"a lossless WebP": func(w http.ResponseWriter) {
			pictureAnswer(w, 200, riff(webpChunk{"VP8L", bytes.Repeat([]byte{0x2f}, 64)}))
		},
		"a WebP with an alpha chunk": func(w http.ResponseWriter) {
			pictureAnswer(w, 200, riff(webpChunk{"VP8X", vp8x(0x10, pictureWidth, pictureHeight)},
				webpChunk{"ALPH", []byte{0, 1, 2}}, webpChunk{"VP8 ", vp8Frame(100, 1)}))
		},
		// A real shape whose simple form is past the limit (the next size up: an odd frame gains its pad byte).
		"the next size up":        func(w http.ResponseWriter) { pictureAnswer(w, 200, chromeShape(vp8Frame(MaxPictureBytes-29, 1))) },
		"far too big":             func(w http.ResponseWriter) { pictureAnswer(w, 200, chromeShape(vp8Frame(2*MaxPictureBytes, 1))) },
		"past the answer's limit": func(w http.ResponseWriter) { pictureAnswer(w, 200, chromeShape(vp8Frame(maxAnswerBytes, 1))) },
		"not base64":              func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"picture":{"data":"!!!","status":200}}`)) },
		"no picture":              func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"evidence":{}}`)) },
		"not JSON":                func(w http.ResponseWriter) { _, _ = w.Write([]byte(`<html>`)) },
		"an empty answer":         func(w http.ResponseWriter) {},
	}
	for name, answer := range cases {
		r, _, _ := runnerAnswering(t, func(_ int, w http.ResponseWriter) { answer(w) })
		if _, err := r.Draw(context.Background(), "https://example.com/"); !errors.Is(err, ErrNotAPicture) {
			t.Errorf("%s: err = %v, want ErrNotAPicture", name, err)
		}
	}
	// * At the limit exactly, it is kept: the limit is on what is kept, so Chrome's wrapping over it does not count.
	r, _, _ := runnerAnswering(t, func(_ int, w http.ResponseWriter) { pictureAnswer(w, 200, chromeShape(atTheLimit)) })
	if got, err := r.Draw(context.Background(), "https://example.com/"); err != nil || len(got) != MaxPictureBytes {
		t.Errorf("a picture of exactly MaxPictureBytes: %d bytes, %v; want it kept", len(got), err)
	}
}

func TestDrawReportsTheRunnersRefusal(t *testing.T) {
	r, _, _ := runnerAnswering(t, func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusBadRequest) })
	if _, err := r.Draw(context.Background(), "https://example.com/"); !errors.Is(err, ErrRefused) {
		t.Errorf("err = %v, want ErrRefused", err)
	}
	r, _, _ = runnerAnswering(t, func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) })
	if _, err := r.Draw(context.Background(), "https://example.com/"); err == nil || errors.Is(err, ErrBusy) {
		t.Errorf("a 502: err = %v, want a failure that is not busy", err)
	}
}

func TestDrawWaitsOutABusyRunnerWhileTheJobHasRoom(t *testing.T) {
	r, calls, _ := runnerAnswering(t, func(n int, w http.ResponseWriter) {
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		pictureAnswer(w, 200, chromePic)
	})
	got, err := r.Draw(context.Background(), "https://example.com/")
	if err != nil || !bytes.Equal(got, simplePic) || atomic.LoadInt32(calls) != 3 {
		t.Fatalf("Draw = %v after %d calls; want the picture on the third", err, atomic.LoadInt32(calls))
	}

	// * A deadline with no room for another picture: busy at once, not a wait that cannot end in a picture.
	r, calls, _ = runnerAnswering(t, func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := r.Draw(ctx, "https://example.com/"); !errors.Is(err, ErrBusy) || atomic.LoadInt32(calls) != 1 {
		t.Errorf("err = %v after %d calls, want ErrBusy after one", err, atomic.LoadInt32(calls))
	}
}

func TestNoRunnerWithoutAnAddress(t *testing.T) {
	if NewRunner("", "token") != nil {
		t.Error("NewRunner(\"\") is not nil: pictures would be asked of nothing")
	}
	var r *Runner
	if _, err := r.Draw(context.Background(), "https://example.com/"); err == nil {
		t.Error("a nil runner drew a picture")
	}
}
