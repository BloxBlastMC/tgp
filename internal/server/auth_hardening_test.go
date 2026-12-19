package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/auth"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
)

// A burst of concurrent wrong passwords must not get past the limit while
// earlier attempts are still being checked.
func TestLoginRateLimitConcurrent(t *testing.T) {
	e := newEnv(t)
	e.setup()
	body, _ := json.Marshal(map[string]any{"username": "root", "password": "wrong-password"})
	const n = 40
	var wg sync.WaitGroup
	statuses := make(chan int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// No cookies and no Origin: a non-browser client, which the
			// CSRF check lets through (like the CLI's login).
			res, err := http.Post(e.ts.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
			if err != nil {
				statuses <- -1
				return
			}
			res.Body.Close()
			statuses <- res.StatusCode
		}()
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for s := range statuses {
		counts[s]++
	}
	if counts[http.StatusUnauthorized] > 10 {
		t.Fatalf("%d of %d concurrent bad logins were checked, limit is 10 (statuses %v)", counts[http.StatusUnauthorized], n, counts)
	}
	if counts[http.StatusUnauthorized]+counts[http.StatusTooManyRequests] != n {
		t.Fatalf("unexpected statuses %v", counts)
	}
}

// The username and the email of one account share a failure budget.
func TestLoginRateLimitPerAccount(t *testing.T) {
	e := newEnv(t)
	e.setup()
	c := e.browser()
	for i := 0; i < 10; i++ {
		name := "root"
		if i%2 == 1 {
			name = "root@example.com"
		}
		if r := c.do("POST", "/auth/login", map[string]any{"username": name, "password": "nope"}); r.status != 401 {
			t.Fatalf("attempt %d: %d %s", i, r.status, r.body)
		}
	}
	if r := c.do("POST", "/auth/login", map[string]any{"username": "root@example.com", "password": adminPassword}); r.code() != "rate_limited" {
		t.Fatalf("expected rate limit, got %d %s", r.status, r.body)
	}
}

// Successful logins, and the "code required" step of a 2FA login, don't use
// up the budget.
func TestLoginSuccessDoesNotCount(t *testing.T) {
	e := newEnv(t)
	e.setup()
	for i := 0; i < 15; i++ {
		e.login("root", adminPassword)
	}
}

func TestAdminResetRevokesTokens(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.setup()
	u := e.activeUser(admin, "mallory", "maintainer", "mallorys-password-1")
	tok := e.createToken(u, "read")
	e.withToken(tok).mustDo("GET", "/auth/session", nil, 200)

	var reset struct {
		TempPassword string `json:"temp_password"`
	}
	admin.mustDo("POST", "/admin/users/mallory/reset-password", nil, 200).decode(t, &reset)
	c := e.login("mallory", reset.TempPassword)
	c.mustDo("POST", "/account/password", map[string]any{"current_password": reset.TempPassword, "new_password": "a-fresh-password-2"}, 200)
	if r := e.withToken(tok).do("GET", "/auth/session", nil); r.status != 401 {
		t.Fatalf("token survived admin password reset: %d %s", r.status, r.body)
	}
}

func TestTokenCannotOutliveItself(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.setup()
	r := admin.mustDo("POST", "/account/tokens", map[string]any{"name": "short", "scopes": []string{"write"}, "expires_in_days": 1}, 201)
	var out struct {
		Token string `json:"token"`
	}
	r.decode(t, &out)
	short := e.withToken(out.Token)
	if r := short.do("POST", "/account/tokens", map[string]any{"name": "forever", "scopes": []string{"read"}}); r.status != 403 {
		t.Fatalf("1-day token minted a non-expiring token: %d %s", r.status, r.body)
	}
	if r := short.do("POST", "/account/tokens", map[string]any{"name": "longer", "scopes": []string{"read"}, "expires_in_days": 30}); r.status != 403 {
		t.Fatalf("1-day token minted a 30-day token: %d %s", r.status, r.body)
	}
	// A browser session can still create long-lived tokens.
	admin.mustDo("POST", "/account/tokens", map[string]any{"name": "forever", "scopes": []string{"read"}}, 201)
}

func TestTOTPEnrollmentNeedsSession(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.setup()
	tok := e.createToken(admin, "write")
	if r := e.withToken(tok).do("POST", "/account/totp", nil); r.status != 403 {
		t.Fatalf("token started 2FA enrollment: %d %s", r.status, r.body)
	}
	if r := e.withToken(tok).do("POST", "/account/totp/enable", map[string]any{"code": "123456"}); r.status != 403 {
		t.Fatalf("token enabled 2FA: %d %s", r.status, r.body)
	}
	admin.mustDo("POST", "/account/totp", nil, 200)
}

// A session opened with a temporary password can't set a permanent one
// after the temporary password has expired.
func TestExpiredTempPasswordSessionCannotChangePassword(t *testing.T) {
	e := newEnv(t)
	_, temps := e.setup(map[string]any{"username": "frank", "role": "tester"})
	c := e.login("frank", temps["frank"])
	past := time.Now().Add(-time.Hour)
	if _, err := e.db.NewUpdate().Model((*model.User)(nil)).Set("temp_password_expires_at = ?", past).Where("username = 'frank'").Exec(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := c.do("POST", "/account/password", map[string]any{"current_password": temps["frank"], "new_password": "franks-new-password"})
	if r.status != 401 {
		t.Fatalf("expired temp session changed password: %d %s", r.status, r.body)
	}
	if r := c.do("GET", "/auth/session", nil); r.status != 401 {
		t.Fatalf("expired temp session still valid: %d", r.status)
	}
}

// Failed second factors are audited like failed passwords.
func TestFailedTOTPIsAudited(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.setup()
	var setup struct{ Secret string }
	admin.mustDo("POST", "/account/totp", nil, 200).decode(t, &setup)
	code, err := auth.TOTPCode(setup.Secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	admin.mustDo("POST", "/account/totp/enable", map[string]any{"code": code}, 200)
	e.browser().do("POST", "/auth/login", map[string]any{"username": "root", "password": adminPassword, "totp_code": "000000"})
	n, err := e.db.NewSelect().Table("audit_log").Where("action = ?", "auth.login_failed").Where("details LIKE ?", "%bad_totp%").Count(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("bad_totp audit entries = %d, want 1", n)
	}
}
