package identity

import (
	"testing"

	"familyhub/internal/domain"
)

// A wall panel cannot sign in, so its token is the owner's to create; nobody
// else's account becomes reachable that way.
func TestOwnerCreatesTheTokenOfAPanelOnly(t *testing.T) {
	s := setup(t)
	if _, err := s.CreatePrincipal(ctx, nil, domain.NewPrincipal{Name: "nastenka", DisplayName: "Nástěnka", Profile: domain.ProfilePanel}); err != nil {
		t.Fatal(err)
	}
	_, adam := login(t, s, "adam")
	_, eva := login(t, s, "eva")
	token, c, err := s.CreatePAT(ctx, adam, "nastenka", "Home Assistant")
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Authenticate(ctx, token, domain.AudiencePrivate)
	if err != nil || id.Principal.Profile != domain.ProfilePanel {
		t.Fatal(id, err)
	}
	for _, other := range []string{"eva", "matysek", "mikrofon", "robot"} {
		_, _, err = s.CreatePAT(ctx, adam, other, "x")
		want(t, err, domain.ErrForbidden)
	}
	_, _, err = s.CreatePAT(ctx, eva, "nastenka", "x") // not the owner
	want(t, err, domain.ErrForbidden)
	pat, _, err := s.CreatePAT(ctx, adam, "adam", "cli")
	if err != nil {
		t.Fatal(err)
	}
	viaPAT, _ := s.Authenticate(ctx, pat, domain.AudiencePrivate)
	_, _, err = s.CreatePAT(ctx, viaPAT, "nastenka", "x") // nor the owner's token
	want(t, err, domain.ErrForbidden)
	if err := s.RevokeConnection(ctx, adam, c.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.Authenticate(ctx, token, domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)
}
