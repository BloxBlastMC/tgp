package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/api/apigen"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/apierr"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/audit"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/auth"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
)

var errBadCredentials = apierr.Unauthenticated("invalid username or password")

func rateLimited(until time.Time) error {
	secs := int(time.Until(until).Seconds()) + 1
	return apierr.New(http.StatusTooManyRequests, apierr.CodeRateLimited, "too many failed login attempts; try again in %d seconds", secs).
		WithDetails(map[string]any{"retry_after_seconds": secs})
}

func (a *api) Login(ctx context.Context, req apigen.LoginRequestObject) (apigen.LoginResponseObject, error) {
	s := a.s
	w, r := httpFrom(ctx)
	b := req.Body
	if b == nil {
		return nil, apierr.BadRequest("missing request body")
	}
	ip := clientIP(r)
	ident := strings.ToLower(strings.TrimSpace(b.Username))
	// Attempts are reserved before the password check and only given back
	// if they don't fail, so a burst of concurrent guesses can't slip past
	// the limits while earlier ones are still being checked.
	att := &loginAttempts{s: s}
	defer att.finish()
	if ok, until := att.reserve(s.ipLimiter, "ip:"+ip); !ok {
		return nil, rateLimited(until)
	}
	if ok, until := att.reserve(s.userLimiter, "user:"+ident); !ok {
		return nil, rateLimited(until)
	}
	fail := func(reason string, u *model.User, err error) error {
		att.failed = true
		e := audit.Entry{Actor: u, ActorName: ident, Action: audit.LoginFailed, TargetType: "user", Target: ident, IP: ip, Details: map[string]any{"reason": reason}}
		if err := audit.Record(ctx, s.db, e); err != nil {
			s.log.Warn("audit login failure", "err", err)
		}
		return err
	}

	u := new(model.User)
	err := s.db.NewSelect().Model(u).Where("username = ? OR (email != '' AND email = ?)", ident, ident).Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.checkPassword(ctx, b.Password, ""); err != nil {
			return nil, err
		}
		return nil, fail("unknown_user", nil, errBadCredentials)
	} else if err != nil {
		return nil, err
	}
	// One budget per account too, so its username and email don't each
	// get their own.
	if ok, until := att.reserve(s.userLimiter, accountLimitKey(u)); !ok {
		return nil, rateLimited(until)
	}
	ok, err := s.checkPassword(ctx, b.Password, u.PasswordHash)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fail("bad_password", u, errBadCredentials)
	}
	if u.Disabled {
		return nil, apierr.Forbidden("this account is disabled; contact an admin")
	}
	now := time.Now().UTC()
	if tempPasswordExpired(u, now) {
		return nil, apierr.Unauthenticated("your temporary password has expired; ask an admin to reset it")
	}

	if u.TOTPEnabled {
		code, recovery := strings.TrimSpace(deref(b.TotpCode)), strings.TrimSpace(deref(b.RecoveryCode))
		switch {
		case code != "":
			ok, err := s.consumeTOTP(ctx, u, code, now)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fail("bad_totp", u, apierr.New(http.StatusUnauthorized, apierr.CodeTOTPRequired, "invalid or already used two-factor code"))
			}
		case recovery != "":
			ok, err := s.consumeRecoveryCode(ctx, u, recovery, now)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fail("bad_recovery_code", u, apierr.New(http.StatusUnauthorized, apierr.CodeTOTPRequired, "invalid or already used recovery code"))
			}
			_ = audit.Record(ctx, s.db, audit.Entry{Actor: u, Action: audit.RecoveryCodeUsed, TargetType: "user", Target: u.Username, IP: ip})
		default:
			return nil, apierr.New(http.StatusUnauthorized, apierr.CodeTOTPRequired, "two-factor code required")
		}
	}

	if _, err := s.createSession(ctx, w, r, u); err != nil {
		return nil, err
	}
	u.LastLoginAt = &now
	if _, err := s.db.NewUpdate().Model(u).Column("last_login_at").WherePK().Exec(ctx); err != nil {
		return nil, err
	}
	att.succeeded = true
	if err := audit.Record(ctx, s.db, audit.Entry{Actor: u, Action: audit.LoginSuccess, TargetType: "user", Target: u.Username, IP: ip}); err != nil {
		return nil, err
	}
	return apigen.Login200JSONResponse(sessionResponse(&Principal{User: u, Method: MethodSession})), nil
}

// loginAttempts tracks the rate-limit attempts one login reserved. When the
// login ends they count as failures if it failed; otherwise they are given
// back, and a successful login also clears the account's earlier failures.
type loginAttempts struct {
	s         *Server
	keys      []limiterKey
	failed    bool
	succeeded bool
}

type limiterKey struct {
	l   *auth.FailureLimiter
	key string
}

func (a *loginAttempts) reserve(l *auth.FailureLimiter, key string) (bool, time.Time) {
	ok, until := l.Attempt(key)
	if ok {
		a.keys = append(a.keys, limiterKey{l, key})
	}
	return ok, until
}

func (a *loginAttempts) finish() {
	if a.failed {
		return
	}
	for _, k := range a.keys {
		if a.succeeded && k.l == a.s.userLimiter {
			k.l.Reset(k.key)
		} else {
			k.l.Release(k.key)
		}
	}
}

// accountLimitKey is the per-account rate-limit key shared by login and
// password re-checks.
func accountLimitKey(u *model.User) string { return fmt.Sprintf("uid:%d", u.ID) }

// tempPasswordExpired reports whether u still has to replace a temporary
// password that has expired.
func tempPasswordExpired(u *model.User, now time.Time) bool {
	return u.MustChangePassword && u.TempPasswordExpiresAt != nil && now.After(*u.TempPasswordExpiresAt)
}

// checkPassword verifies pw against hash (an empty hash burns the same time
// and fails). Each argon2id check needs ~19 MiB, so checks run under a
// concurrency cap: a flood of logins queues instead of exhausting memory.
func (s *Server) checkPassword(ctx context.Context, pw, hash string) (bool, error) {
	select {
	case s.pwSem <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-s.pwSem }()
	if hash == "" {
		auth.BurnPasswordCheck(pw)
		return false, nil
	}
	return auth.VerifyPassword(pw, hash) == nil, nil
}

// verifyOwnPassword re-checks a signed-in user's password, under the same
// per-account rate limit as login. wrong is returned for a bad password.
func (s *Server) verifyOwnPassword(ctx context.Context, u *model.User, pw string, wrong error) error {
	key := accountLimitKey(u)
	if ok, until := s.userLimiter.Attempt(key); !ok {
		return rateLimited(until)
	}
	ok, err := s.checkPassword(ctx, pw, u.PasswordHash)
	if err != nil {
		s.userLimiter.Release(key)
		return err
	}
	if !ok {
		return wrong
	}
	s.userLimiter.Release(key)
	return nil
}

// consumeTOTP verifies code and records its time step so it can't be reused.
// The conditional update makes concurrent logins with the same code safe.
func (s *Server) consumeTOTP(ctx context.Context, u *model.User, code string, now time.Time) (bool, error) {
	secret, err := s.box.Open(u.TOTPSecretEnc, totpAAD(u.ID))
	if err != nil {
		return false, fmt.Errorf("decrypt totp secret for %s: %w", u.Username, err)
	}
	step, ok := auth.VerifyTOTP(string(secret), code, u.TOTPLastStep, now)
	if !ok {
		return false, nil
	}
	res, err := s.db.NewUpdate().Model((*model.User)(nil)).Set("totp_last_step = ?", step).
		Where("id = ?", u.ID).Where("totp_last_step < ?", step).Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Server) consumeRecoveryCode(ctx context.Context, u *model.User, code string, now time.Time) (bool, error) {
	res, err := s.db.NewUpdate().Model((*model.RecoveryCode)(nil)).Set("used_at = ?", now).
		Where("user_id = ?", u.ID).Where("code_hash = ?", auth.HashToken(auth.NormalizeRecoveryCode(code))).Where("used_at IS NULL").Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func totpAAD(userID int64) string { return fmt.Sprintf("totp:%d", userID) }

func (a *api) Logout(ctx context.Context, _ apigen.LogoutRequestObject) (apigen.LogoutResponseObject, error) {
	s := a.s
	w, r := httpFrom(ctx)
	p := mustPrincipal(ctx)
	if p.Session != nil {
		if _, err := s.db.NewDelete().Model(p.Session).WherePK().Exec(ctx); err != nil {
			return nil, err
		}
	}
	s.clearSessionCookie(w, r)
	_ = audit.Record(ctx, s.db, audit.Entry{Actor: p.User, Action: audit.Logout, TargetType: "user", Target: p.User.Username, IP: clientIP(r)})
	return apigen.Logout204Response{}, nil
}

func sessionResponse(p *Principal) apigen.Session {
	out := apigen.Session{
		User:               toAPIUser(p.User),
		AuthMethod:         apigen.SessionAuthMethod(p.Method),
		MustChangePassword: p.User.MustChangePassword,
	}
	if p.Method == MethodToken || p.Method == MethodJob {
		sc := append([]string{}, p.Scopes...)
		out.TokenScopes = &sc
	}
	return out
}

func (a *api) GetSession(ctx context.Context, _ apigen.GetSessionRequestObject) (apigen.GetSessionResponseObject, error) {
	return apigen.GetSession200JSONResponse(sessionResponse(mustPrincipal(ctx))), nil
}

func (a *api) ChangePassword(ctx context.Context, req apigen.ChangePasswordRequestObject) (apigen.ChangePasswordResponseObject, error) {
	s := a.s
	_, r := httpFrom(ctx)
	p := mustPrincipal(ctx)
	b := req.Body
	if b == nil {
		return nil, apierr.BadRequest("missing request body")
	}
	u := p.User
	if tempPasswordExpired(u, time.Now().UTC()) {
		// A session opened with a temporary password can't outlive it.
		if _, err := s.db.NewDelete().Model((*model.Session)(nil)).Where("user_id = ?", u.ID).Exec(ctx); err != nil {
			return nil, err
		}
		return nil, apierr.Unauthenticated("your temporary password has expired; ask an admin to reset it")
	}
	if err := s.verifyOwnPassword(ctx, u, b.CurrentPassword, apierr.Validation("current password is incorrect")); err != nil {
		return nil, err
	}
	if err := auth.ValidatePassword(b.NewPassword); err != nil {
		return nil, apierr.Validation("%v", err)
	}
	if b.NewPassword == b.CurrentPassword {
		return nil, apierr.Validation("new password must be different from the current one")
	}
	hash, err := auth.HashPassword(b.NewPassword)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	wasTemp := u.MustChangePassword
	u.PasswordHash = hash
	u.MustChangePassword = false
	u.TempPasswordExpiresAt = nil
	u.PasswordChangedAt = &now
	u.UpdatedAt = now
	if _, err := s.db.NewUpdate().Model(u).Column("password_hash", "must_change_password", "temp_password_expires_at", "password_changed_at", "updated_at").WherePK().Exec(ctx); err != nil {
		return nil, err
	}
	// Sign out every other session.
	q := s.db.NewDelete().Model((*model.Session)(nil)).Where("user_id = ?", u.ID)
	if p.Session != nil {
		q = q.Where("id != ?", p.Session.ID)
	}
	if _, err := q.Exec(ctx); err != nil {
		return nil, err
	}
	if err := audit.Record(ctx, s.db, audit.Entry{Actor: u, Action: audit.PasswordChange, TargetType: "user", Target: u.Username, IP: clientIP(r),
		Details: map[string]any{"was_temporary": wasTemp}}); err != nil {
		return nil, err
	}
	return apigen.ChangePassword200JSONResponse(toAPIUser(u)), nil
}

func (a *api) ListUsers(ctx context.Context, _ apigen.ListUsersRequestObject) (apigen.ListUsersResponseObject, error) {
	var us []model.User
	if err := a.s.db.NewSelect().Model(&us).Where("disabled = ?", false).Order("username ASC").Scan(ctx); err != nil {
		return nil, err
	}
	out := make(apigen.ListUsers200JSONResponse, 0, len(us))
	for _, u := range us {
		out = append(out, apigen.UserSummary{Id: u.ID, Username: u.Username, DisplayName: u.DisplayName, Role: apigen.Role(u.Role)})
	}
	return out, nil
}

// requirePassword re-checks the caller's password for sensitive actions.
func (s *Server) requirePassword(ctx context.Context, u *model.User, pw string) error {
	return s.verifyOwnPassword(ctx, u, pw, apierr.Validation("password is incorrect"))
}
