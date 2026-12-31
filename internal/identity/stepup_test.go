package identity

import (
	"testing"

	"familyhub/internal/domain"
)

// A stolen session must not be able to replace the login of its own account.
func TestNoSelfResetFromBrowser(t *testing.T) {
	s := setup(t)
	_, adam := login(t, s, "adam")
	if _, _, err := s.CreateInvite(ctx, adam, "adam", 0); err == nil {
		t.Fatal("reset link for the own account")
	}
	// A first invitation stays simple.
	if _, _, err := s.CreateInvite(ctx, adam, "eva", 0); err != nil {
		t.Fatal(err)
	}
	// The host still recovers.
	if _, _, err := s.CreateInvite(ctx, nil, "adam", 0); err != nil {
		t.Fatal(err)
	}
}

func TestChangePassword(t *testing.T) {
	s := setup(t)
	other, _ := login(t, s, "adam")
	mine, _, err := s.Login(ctx, "adam", pw, domain.AudiencePrivate)
	if err != nil {
		t.Fatal(err)
	}
	me, err := s.Authenticate(ctx, mine, domain.AudiencePrivate)
	if err != nil {
		t.Fatal(err)
	}
	pat, _, err := s.CreatePAT(ctx, me, "adam", "cli")
	if err != nil {
		t.Fatal(err)
	}
	const next = "uplne-jine-heslo-7"
	want(t, s.ChangePassword(ctx, me, "spatne-heslo-123", next, domain.AudiencePrivate), domain.ErrUnauthorized)
	want(t, s.ChangePassword(ctx, me, pw, "kratke", domain.AudiencePrivate), domain.ErrInvalid)
	if err := s.ChangePassword(ctx, me, pw, next, domain.AudiencePrivate); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Login(ctx, "adam", next, domain.AudiencePrivate); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Login(ctx, "adam", pw, domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)
	// Other browsers are signed out; this one and the apps stay.
	_, err = s.Authenticate(ctx, other, domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)
	for _, token := range []string{mine, pat} {
		if _, err := s.Authenticate(ctx, token, domain.AudiencePrivate); err != nil {
			t.Error(err)
		}
	}
	// Wrong old passwords count like wrong logins.
	for range lockAfter {
		_ = s.ChangePassword(ctx, me, "spatne-heslo-123", pw, domain.AudiencePrivate)
	}
	_, _, err = s.Login(ctx, "adam", next, domain.AudiencePrivate)
	want(t, err, domain.ErrRateLimited)
}
