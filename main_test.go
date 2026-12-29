package main

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// These tests drive the real redirectHandler against the database opened by
// init() (point it at a local Postgres via POSTGRES_HOST/PORT env vars). They
// verify the security-relevant behaviour (hashed lookup, 404-vs-303, method
// guard) and the access logging (stdout JSON + click_events persistence).

const (
	secretPath = "wWD56zKM3ft5sr7p8xGjmQ" // a sample 128-bit path
	destURL    = "https://example.com/destination"
	sampleLbl  = "sample-secret"
)

func seed(t *testing.T) {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS redirects (
		path_hash CHAR(64) PRIMARY KEY, redirect_url TEXT, label VARCHAR(255),
		description TEXT)`); err != nil {
		t.Fatalf("create redirects: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS click_events (
		id BIGSERIAL PRIMARY KEY, ts TIMESTAMPTZ NOT NULL, outcome VARCHAR(16) NOT NULL,
		path TEXT, label VARCHAR(255), redirect_url TEXT, client_ip TEXT, country VARCHAR(8),
		user_agent TEXT, referrer TEXT, is_self BOOLEAN NOT NULL DEFAULT false)`); err != nil {
		t.Fatalf("create click_events: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO redirects (path_hash, redirect_url, label) VALUES ($1, $2, $3)
		ON CONFLICT (path_hash) DO UPDATE SET redirect_url = EXCLUDED.redirect_url, label = EXCLUDED.label`,
		hashPath(secretPath), destURL, sampleLbl); err != nil {
		t.Fatalf("seed row: %v", err)
	}
}

func TestExistingPathRedirects(t *testing.T) {
	seed(t)
	rr := httptest.NewRecorder()
	redirectHandler(rr, httptest.NewRequest(http.MethodGet, "/"+secretPath, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); loc != destURL {
		t.Fatalf("want Location %q, got %q", destURL, loc)
	}
}

// A parked link (registered, but redirect_url NULL) 404s like a miss to the
// visitor, but logs as a hit (with no redirect_url) carrying the label.
func TestParkedPathIs404AndLogged(t *testing.T) {
	seed(t)
	const parkedPath = "parked-test-path"
	if _, err := db.Exec(`INSERT INTO redirects (path_hash, redirect_url, label) VALUES ($1, NULL, 'parked-lbl')
		ON CONFLICT (path_hash) DO UPDATE SET redirect_url = NULL, label = 'parked-lbl'`,
		hashPath(parkedPath)); err != nil {
		t.Fatalf("seed parked row: %v", err)
	}
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	rr := httptest.NewRecorder()
	redirectHandler(rr, httptest.NewRequest(http.MethodGet, "/"+parkedPath, nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404 for parked link, got %d", rr.Code)
	}
	for _, want := range []string{`"outcome":"hit"`, "parked-lbl"} {
		if !bytes.Contains(buf.Bytes(), []byte(want)) {
			t.Fatalf("log line missing %q; got: %s", want, buf.String())
		}
	}
	if bytes.Contains(buf.Bytes(), []byte(`"redirect_url"`)) {
		t.Fatalf("parked hit must not log a redirect_url; got: %s", buf.String())
	}
}

func TestMissingPathIs404(t *testing.T) {
	seed(t)
	rr := httptest.NewRecorder()
	redirectHandler(rr, httptest.NewRequest(http.MethodGet, "/definitely-not-a-real-link", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rr.Code)
	}
}

func TestNonGetIsRejected(t *testing.T) {
	rr := httptest.NewRecorder()
	redirectHandler(rr, httptest.NewRequest(http.MethodPost, "/"+secretPath, nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("want 405, got %d", rr.Code)
	}
}

func TestOverlongPathIs404(t *testing.T) {
	rr := httptest.NewRecorder()
	long := "/" + string(bytes.Repeat([]byte("a"), maxPathLen+1))
	redirectHandler(rr, httptest.NewRequest(http.MethodGet, long, nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404 for overlong path, got %d", rr.Code)
	}
}

// A hit is logged to stdout as JSON carrying the path, outcome and label.
func TestClickLoggedToStdout(t *testing.T) {
	seed(t)
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	redirectHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/"+secretPath, nil))

	out := buf.String()
	for _, want := range []string{"click", secretPath, `"outcome":"hit"`, sampleLbl} {
		if !bytes.Contains(buf.Bytes(), []byte(want)) {
			t.Fatalf("log line missing %q; got: %s", want, out)
		}
	}
}

// insertEvent persists a full event row (empty fields become NULL).
func TestInsertEventPersists(t *testing.T) {
	seed(t)
	ev := &clickEvent{
		Time: time.Now().UTC(), Outcome: "hit", Path: secretPath, Label: sampleLbl, RedirectURL: destURL,
		ClientIP: "203.0.113.7", Country: "DE", UserAgent: "test-agent", Referrer: "https://example.org/",
	}
	if err := insertEvent(ev); err != nil {
		t.Fatalf("insertEvent: %v", err)
	}
	var outcome, path, redirectURL, ip, country string
	err := db.QueryRow(
		`SELECT outcome, path, redirect_url, client_ip, country FROM click_events
		 WHERE path=$1 AND user_agent='test-agent' ORDER BY id DESC LIMIT 1`, secretPath).
		Scan(&outcome, &path, &redirectURL, &ip, &country)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if outcome != "hit" || path != secretPath || redirectURL != destURL || ip != "203.0.113.7" || country != "DE" {
		t.Fatalf("row mismatch: outcome=%s path=%s redirect_url=%s ip=%s country=%s", outcome, path, redirectURL, ip, country)
	}
}

func TestSelfCookie(t *testing.T) {
	for _, c := range []struct {
		name, value    string
		self, authelia bool
	}{
		{"", "", false, false},
		{"umami_self", "1", false, false},
		{"umami_self", "launcher", false, false},
		{"umami_self", "authelia", true, false},
		{"umami_self", "0", false, false},
		{"umami_self", "", false, false},
		{"authelia_session", "abc", true, true},
		{"authelia_session", "", false, false},
		{"other", "1", false, false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/x", nil)
		if c.name != "" {
			r.AddCookie(&http.Cookie{Name: c.name, Value: c.value})
		}
		ev := newEvent(r, "/x")
		if ev.Self != c.self || ev.selfAuthelia != c.authelia {
			t.Errorf("%s=%q: self %v authelia %v, want %v %v", c.name, c.value, ev.Self, ev.selfAuthelia, c.self, c.authelia)
		}
	}
}

func TestOwnDomain(t *testing.T) {
	for h, want := range map[string]bool{
		"goto.conrad-klaus.de": true, "conrad-klaus.de": true, "QR.Conrad-Klaus.de:443": true,
		"conrad-klaus.de.evil.example": false, "xconrad-klaus.de": false, "localhost:8080": false,
	} {
		if ownDomain(h) != want {
			t.Errorf("ownDomain(%q) = %v", h, !want)
		}
	}
}

// An Authelia session on a conrad-klaus.de host leaves the domain-wide
// umami_self cookie; the cookie alone, or another host, doesn't.
func TestAutheliaSetsSelfCookie(t *testing.T) {
	for _, c := range []struct {
		host, cookie, value string
		want                bool
	}{
		{"goto.conrad-klaus.de", "authelia_session", "abc", true},
		{"goto.conrad-klaus.de", "umami_self", "authelia", false},
		{"goto.conrad-klaus.de", "", "", false},
		{"localhost:8080", "authelia_session", "abc", false},
	} {
		r := httptest.NewRequest(http.MethodPost, "/"+secretPath, nil) // rejected: no database needed
		r.Host = c.host
		if c.cookie != "" {
			r.AddCookie(&http.Cookie{Name: c.cookie, Value: c.value})
		}
		rr := httptest.NewRecorder()
		redirectHandler(rr, r)
		got := rr.Header().Get("Set-Cookie")
		if (got == selfCookie) != c.want || (!c.want && got != "") {
			t.Errorf("%s %s: Set-Cookie %q", c.host, c.cookie, got)
		}
	}
}

// The owner's hits go to Umami with tag and profile; others without.
func TestReportTagsSelf(t *testing.T) {
	got := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d struct{ Payload map[string]any }
		_ = json.NewDecoder(r.Body).Decode(&d)
		got <- d.Payload
	}))
	defer srv.Close()
	oldURL, oldSites := umamiURL, umamiWebsites
	umamiURL, umamiWebsites = srv.URL, map[string]string{"goto.example": "site-id"}
	defer func() { umamiURL, umamiWebsites = oldURL, oldSites }()

	for _, c := range []struct {
		self, authelia bool
		id             any
	}{{false, false, nil}, {true, false, meCookie}, {true, true, meAuthelia}} {
		reportToUmami(&clickEvent{Outcome: "hit", Host: "goto.example", Label: "l", Self: c.self, selfAuthelia: c.authelia})
		p := <-got
		wantTag := any(nil)
		if c.self {
			wantTag = meTag
		}
		if p["tag"] != wantTag || p["id"] != c.id {
			t.Errorf("self %v authelia %v: payload %v", c.self, c.authelia, p)
		}
	}
}
