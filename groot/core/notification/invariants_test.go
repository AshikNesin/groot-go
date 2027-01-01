package notification

// Implicit invariants of package notification, each proved.
//
// Levels: EXHAUSTIVE enumerates a finite domain (a proof for it) and
// PROPERTY samples generated inputs with a fixed seed (evidence).
// Pushover is the one thing mocked: an httptest server stands in for it.

import (
	"context"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ashiknesin/groot-go/groot/core/config"
)

// invPushover records every request and answers with the status set.
type invPushover struct {
	mu     sync.Mutex
	status int
	forms  []url.Values
	reqs   []*http.Request
	srv    *httptest.Server
}

func newInvPushover(t *testing.T) *invPushover {
	p := &invPushover{status: 200}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		p.mu.Lock()
		p.forms = append(p.forms, form)
		p.reqs = append(p.reqs, r)
		status := p.status
		p.mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"status":1}`)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *invPushover) notifier(user, token string) *Notifier {
	return New(config.Env{PushoverUser: user, PushoverToken: token},
		Options{APIURL: p.srv.URL + "/1/messages.json", Logger: slog.New(slog.DiscardHandler)})
}

// Invariant: nothing is sent unless both keys are set: with either
// missing, Send reports sent=false, no error, and makes no request.
// EXHAUSTIVE over the four key states.
func TestInvariant_NoKeysNoRequest(t *testing.T) {
	p := newInvPushover(t)
	for _, c := range []struct {
		user, token string
		enabled     bool
	}{{"", "", false}, {"user", "", false}, {"", "token", false}, {"user", "token", true}} {
		n := p.notifier(c.user, c.token)
		before := len(p.forms)
		sent, err := n.Send(context.Background(), Notification{Title: "t", Message: "m"})
		startErr := n.SendServerStartup(context.Background(), 3000, "production")
		made := len(p.forms) - before
		if n.Enabled() != c.enabled || sent != c.enabled || err != nil || startErr != nil || (made != 0) != c.enabled {
			t.Errorf("user %q, token %q: enabled %v, sent %v, %v, %v, %d requests", c.user, c.token, n.Enabled(), sent, err, startErr, made)
		}
	}
	last := p.forms[len(p.forms)-1]
	if last.Get("title") != "Server started" || last.Get("message") != "Server is running on port 3000 in production mode" {
		t.Errorf("startup ping %v", last)
	}
}

// Invariant: a notification counts as sent exactly when Pushover
// answers 2xx; any other status is an error naming it, and the error
// never holds a key. EXHAUSTIVE over every status 200..599.
func TestInvariant_OnlyA2xxIsSent(t *testing.T) {
	p := newInvPushover(t)
	n := p.notifier("user-key-123", "api-token-456")
	for status := 200; status <= 599; status++ {
		p.mu.Lock()
		p.status = status
		p.mu.Unlock()
		sent, err := n.Send(context.Background(), Notification{Title: "t", Message: "m"})
		if ok := status <= 299; sent != ok || (err == nil) != ok {
			t.Fatalf("status %d: sent %v, %v", status, sent, err)
		}
		if err != nil && (err.Error() != "Pushover request failed with status "+strconv.Itoa(status) ||
			strings.Contains(err.Error(), "user-key-123") || strings.Contains(err.Error(), "api-token-456")) {
			t.Fatalf("status %d: %v", status, err)
		}
	}
	if len(p.forms) != 400 {
		t.Errorf("%d requests for 400 sends", len(p.forms))
	}
}

// Invariant: whatever text a notification carries reaches Pushover
// unchanged, as one form field each; the keys travel in the body, never
// in the URL; url and url_title are sent only when set. PROPERTY over
// seeded random texts.
func TestInvariant_FieldsArriveUnchanged(t *testing.T) {
	p := newInvPushover(t)
	n := p.notifier("user-key-123", "api-token-456")
	rng := rand.New(rand.NewPCG(41, 42))
	runes := []rune("ab &=+%#?/;\n\r\t\x00\"'<>\u00e9\u4e16\U0001F600")
	text := func() string {
		out := make([]rune, rng.IntN(30))
		for i := range out {
			out[i] = runes[rng.IntN(len(runes))]
		}
		return string(out)
	}
	for i := 0; i < 300; i++ {
		note := Notification{Title: text(), Message: text(), Priority: rng.IntN(5) - 2}
		if i%2 == 0 {
			note.URL, note.URLTitle = "https://example.com/?q="+text(), text()
		}
		sent, err := n.Send(context.Background(), note)
		if !sent || err != nil {
			t.Fatalf("send %+v: %v, %v", note, sent, err)
		}
		form, req := p.forms[len(p.forms)-1], p.reqs[len(p.reqs)-1]
		want := url.Values{"token": {"api-token-456"}, "user": {"user-key-123"}, "title": {note.Title}, "message": {note.Message}, "priority": {strconv.Itoa(note.Priority)}}
		if note.URL != "" {
			want.Set("url", note.URL)
		}
		if note.URLTitle != "" {
			want.Set("url_title", note.URLTitle)
		}
		if form.Encode() != want.Encode() {
			t.Fatalf("sent %+v, Pushover got %v", note, form)
		}
		if req.Method != "POST" || req.URL.Path != "/1/messages.json" || req.URL.RawQuery != "" || req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
			strings.Contains(req.URL.String(), "token") || req.Header.Get("Authorization") != "" {
			t.Fatalf("request %s %s %v", req.Method, req.URL, req.Header)
		}
	}
}

// Invariant: a failed or cancelled request is an error with sent=false,
// and the error never holds a key. EXHAUSTIVE over the two failures.
func TestInvariant_TransportFailuresAreErrors(t *testing.T) {
	p := newInvPushover(t)
	n := p.notifier("user-key-123", "api-token-456")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sent, err := n.Send(ctx, Notification{Title: "t", Message: "m"})
	if sent || err == nil || !strings.HasPrefix(err.Error(), "pushover request: ") {
		t.Errorf("cancelled: %v, %v", sent, err)
	}
	p.srv.Close()
	sent, err2 := n.Send(context.Background(), Notification{Title: "t", Message: "m"})
	if sent || err2 == nil {
		t.Errorf("server gone: %v, %v", sent, err2)
	}
	for _, e := range []error{err, err2} {
		if e != nil && (strings.Contains(e.Error(), "user-key-123") || strings.Contains(e.Error(), "api-token-456")) {
			t.Errorf("the error holds a key: %v", e)
		}
	}
	if New(config.Env{}, Options{}).url != "https://api.pushover.net/1/messages.json" {
		t.Error("the default endpoint is not Pushover's")
	}
}
