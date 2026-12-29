package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	_ "github.com/lib/pq"
)

var db *sql.DB

// maxPathLen caps the incoming path length. A base64url-encoded 128-bit secret
// is 22 chars; vanity links are short. Anything much longer is junk or an
// enumeration probe — reject it before touching the database. Also bounds the
// work an unauthenticated client can force us to do (cheap DoS guard).
const maxPathLen = 128

func init() {
	var err error

	// Retrieve environment variables.
	postgresUser := os.Getenv("POSTGRES_USER")
	postgresPassword := os.Getenv("POSTGRES_PASSWORD")
	postgresDB := os.Getenv("POSTGRES_DB") // Database name
	// Host defaults to "db" (the in-cluster / compose service name) but is
	// overridable via POSTGRES_HOST — which the k8s Deployment already sets, and
	// which lets tests point at a local database. Optional POSTGRES_PORT too.
	postgresHost := os.Getenv("POSTGRES_HOST")
	if postgresHost == "" {
		postgresHost = "db"
	}
	postgresPort := os.Getenv("POSTGRES_PORT")
	if postgresPort == "" {
		postgresPort = "5432"
	}

	// Set up the database connection string using environment variables.
	connectionString := fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable", postgresUser, postgresPassword, postgresHost, postgresPort, postgresDB)

	// Open the database connection.
	db, err = sql.Open("postgres", connectionString)
	if err != nil {
		log.Fatal(err)
	}

	// Check the database connection, for up to 30 s: a new pod can start
	// before the node lets it reach the database (kube-router applies the
	// network policy for a new pod a moment after it starts: "connection
	// refused"), and before, it exited and was restarted.
	for i := 1; ; i++ {
		if err = db.Ping(); err == nil {
			break
		}
		if i == 30 {
			log.Fatal(err)
		}
		time.Sleep(time.Second)
	}
}

// hashPath returns the lowercase hex SHA-256 of the path. The database stores
// only this hash (never the plaintext path), so a DB or backup leak cannot
// recover working secret links: reversing the hash of a 128-bit random path is
// infeasible. Lookups are therefore always an exact match on a fixed-length
// 64-char key, which also makes the query's work independent of whether the
// path exists — no timing side channel distinguishes a hit from a miss.
func hashPath(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

// clickEvent is one resolve attempt. It is logged as a single JSON line to
// stdout (for live `kubectl logs -f`) and persisted to the click_events table
// for analytics ("who clicked what, when, how often"). The requested path is
// recorded verbatim — this is an intentional access log, so a successful secret
// path does appear here.
type clickEvent struct {
	Time        time.Time `json:"time"`
	Outcome     string    `json:"outcome"` // hit | miss | rejected | error (a hit with empty redirect_url = parked link)
	Path        string    `json:"path"`
	Label       string    `json:"label,omitempty"`
	RedirectURL string    `json:"redirect_url,omitempty"` // destination at click time, on a hit
	ClientIP    string    `json:"client_ip,omitempty"`
	Country     string    `json:"country,omitempty"`
	UserAgent   string    `json:"user_agent,omitempty"`
	Referrer    string    `json:"referrer,omitempty"`
	// The owner's own browser (isSelf): logged, and reported to Umami with
	// tag meTag and a profile (meAuthelia or meCookie), so its dashboard
	// filters it out.
	Self bool `json:"self,omitempty"`
	// Not logged; for the Umami report only.
	Host     string `json:"-"`
	Language string `json:"-"`
	// Self because of an Authelia session: the answer also sets selfCookie.
	selfAuthelia bool
}

// newEvent captures the non-body request context up front (before we respond),
// so the record() goroutine never touches the *http.Request after the handler
// returns. Cf-Connecting-IP / CF-IPCountry are set by Cloudflare and trustworthy
// here because the cloudflare-only middleware guarantees traffic came via CF.
func newEvent(r *http.Request, path string) *clickEvent {
	ev := &clickEvent{
		Time:      time.Now().UTC(),
		Path:      path,
		ClientIP:  r.Header.Get("Cf-Connecting-IP"),
		Country:   r.Header.Get("Cf-IPCountry"),
		UserAgent: r.UserAgent(),
		Referrer:  r.Referer(),
		Host:      r.Host,
		Language:  strings.SplitN(strings.SplitN(r.Header.Get("Accept-Language"), ",", 2)[0], ";", 2)[0],
	}
	ev.Self, ev.selfAuthelia = isSelf(r)
	return ev
}

// record emits the event to stdout immediately, then persists it in the
// background. The DB write is deliberately off the request path: a slow or
// failing insert must never delay or break a redirect (best-effort logging).
func record(ev *clickEvent) {
	if b, err := json.Marshal(ev); err == nil {
		log.Printf("click %s", b)
	}
	go func() {
		if err := insertEvent(ev); err != nil {
			log.Printf("click log insert failed: %v", err)
		}
	}()
	go reportToUmami(ev)
}

// Umami visitor statistics (personal-infrastructure platform/umami.ts): a
// redirect has no page to run Umami's script, so the app reports each hit
// itself, server-side, with the visitor's own User-Agent (Umami drops bots by
// it) and Cloudflare's client IP and country headers (Umami's CLIENT_IP_HEADER
// is cf-connecting-ip; it derives country and an anonymous visitor hash from
// them and stores no IP). Off unless UMAMI_URL is set. UMAMI_WEBSITES maps
// host to website ID: "goto.example.org=<uuid>,qr.example.org=<uuid>".
//
// The link's label is reported, never its path: a path can be a secret.
var (
	umamiURL      = os.Getenv("UMAMI_URL")
	umamiWebsites = parseWebsites(os.Getenv("UMAMI_WEBSITES"))
	umamiClient   = &http.Client{Timeout: 3 * time.Second}
)

func parseWebsites(s string) map[string]string {
	m := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		if host, id, ok := strings.Cut(strings.TrimSpace(pair), "="); ok {
			m[host] = id
		}
	}
	return m
}

// The owner, as personal-infrastructure's umami-ingest (platform/umami.ts)
// files their visits to the sites: the same tag and distinct ID, and the same
// cookie, so a browser marked on one is marked on all.
const (
	meTag      = "me"
	meAuthelia = "Conrad Klaus"          // an Authelia session (its only user, ckl)
	meCookie   = "Conrad Klaus (cookie)" // only the marker an Authelia session left
	selfDomain = "conrad-klaus.de"
	selfCookie = "umami_self=authelia; Domain=" + selfDomain + "; Path=/; Max-Age=34560000; Secure; HttpOnly; SameSite=Lax"
)

// isSelf: the click is the owner's own, and whether that is from an Authelia
// session. Either the browser is logged in to Authelia (its session cookie,
// domain conrad-klaus.de, reaches every subdomain; Authelia has one user), or
// it carries the marker umami_self=authelia (selfCookie, set by the ingest or
// here; other values, from an opt-out page until 2026-12-29, don't count).
// Only presence counts, never a session's value (not logged): a visitor who
// forges one only gets their own clicks filed as the owner's.
func isSelf(r *http.Request) (self, authelia bool) {
	if c, err := r.Cookie("authelia_session"); err == nil && c.Value != "" {
		return true, true
	}
	c, err := r.Cookie("umami_self")
	return err == nil && c.Value == "authelia", false
}

// ownDomain: host is conrad-klaus.de or below it (selfCookie applies there).
func ownDomain(host string) bool {
	h := strings.ToLower(strings.SplitN(host, ":", 2)[0])
	return h == selfDomain || strings.HasSuffix(h, "."+selfDomain)
}

func reportToUmami(ev *clickEvent) {
	website := umamiWebsites[ev.Host]
	if umamiURL == "" || website == "" || ev.Outcome != "hit" {
		return
	}
	label := ev.Label
	if label == "" {
		label = "unbenannt"
	}
	payload := map[string]any{
		"website":  website,
		"hostname": ev.Host,
		"url":      "/" + label,
		"title":    label,
		"referrer": ev.Referrer,
		"language": ev.Language,
	}
	if ev.Self {
		payload["tag"] = meTag
		payload["id"] = meCookie
		if ev.selfAuthelia {
			payload["id"] = meAuthelia
		}
	}
	body, _ := json.Marshal(map[string]any{"type": "event", "payload": payload})
	req, err := http.NewRequest(http.MethodPost, umamiURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", ev.UserAgent)
	if ev.ClientIP != "" {
		req.Header.Set("Cf-Connecting-Ip", ev.ClientIP)
	}
	if ev.Country != "" {
		req.Header.Set("Cf-Ipcountry", ev.Country)
	}
	resp, err := umamiClient.Do(req)
	if err != nil {
		log.Printf("umami report failed: %v", err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Printf("umami report: HTTP %d", resp.StatusCode)
	}
}

// insertEvent persists one event. Empty strings are stored as NULL.
func insertEvent(ev *clickEvent) error {
	_, err := db.Exec(
		`INSERT INTO click_events (ts, outcome, path, label, redirect_url, client_ip, country, user_agent, referrer, is_self)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		ev.Time, ev.Outcome, ev.Path,
		nullify(ev.Label), nullify(ev.RedirectURL), nullify(ev.ClientIP), nullify(ev.Country),
		nullify(ev.UserAgent), nullify(ev.Referrer), ev.Self,
	)
	return err
}

func nullify(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func redirectHandler(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	ev := newEvent(r, path)
	defer record(ev)
	if ev.selfAuthelia && ownDomain(r.Host) {
		w.Header().Add("Set-Cookie", selfCookie)
	}

	// A redirector only ever answers GETs (and HEADs). Reject everything else
	// without touching the database.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		ev.Outcome = "rejected"
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	if path == "" || len(path) > maxPathLen {
		ev.Outcome = "rejected"
		serve404(w)
		return
	}

	var redirectURL, label sql.NullString
	err := db.QueryRow("SELECT redirect_url, label FROM redirects WHERE path_hash = $1", hashPath(path)).Scan(&redirectURL, &label)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			ev.Outcome = "miss"
			serve404(w)
		} else {
			// Genuine infrastructure error (DB down, etc.) — not an existence signal.
			ev.Outcome = "error"
			log.Printf("lookup failed: %v", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		}
		return
	}

	// A registered link with no destination yet (NULL/empty redirect_url) is
	// "parked": e.g. a QR code already in print whose target isn't live. To the
	// visitor it is indistinguishable from a miss (404), but it counts as a
	// regular hit with an empty redirect_url, so pre-activation scans show up
	// in the dashboard's hit counts alongside everything else.
	if redirectURL.String == "" {
		ev.Outcome = "hit"
		ev.Label = label.String
		serve404(w)
		return
	}

	ev.Outcome = "hit"
	ev.Label = label.String
	// Log the destination as it was at click time: if the link is later
	// repointed, the history still shows where each click actually went.
	ev.RedirectURL = redirectURL.String
	http.Redirect(w, r, redirectURL.String, http.StatusSeeOther)
}

func serve404(w http.ResponseWriter) {
	// Deliberately a plain-text "404 Not Found" returned as a proper HTTP 404
	// response (status code + text/plain body) — preferred over a styled HTML
	// error page. http.Error sets the status and writes the text in one call,
	// so there's no static asset to ship (see Dockerfile / removed static/).
	http.Error(w, "404 Not Found", http.StatusNotFound)
}

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", redirectHandler)

	// Explicit timeouts instead of http.ListenAndServe's zero-value (no limit)
	// defaults, which leave the server open to slowloris-style resource
	// exhaustion from clients that trickle bytes and never finish a request.
	srv := &http.Server{
		Addr:              ":8080",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Health on its own port, for the kubelet's readiness probe only: the
	// Service and the public routes carry 8080 alone, so the internet never
	// reaches it, and "/" on 8080 stays a pure link lookup (every path there
	// is counted as a click). Ready means the database answers: without it
	// every lookup would be a 500, and an unready pod gets a clean 503 from
	// Traefik instead while a new pod waits for its database.
	health := http.NewServeMux()
	health.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := db.PingContext(ctx); err != nil {
			http.Error(w, "database unreachable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	healthSrv := &http.Server{
		Addr:              ":8081",
		Handler:           health,
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       2 * time.Second,
		WriteTimeout:      5 * time.Second,
	}
	go func() { log.Fatal(healthSrv.ListenAndServe()) }()

	fmt.Println("Server starting on port 8080 (health on 8081)...")
	log.Fatal(srv.ListenAndServe())
}
