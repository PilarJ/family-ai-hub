package identity

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
)

const pw = "velmi-dlouhe-heslo-1"

var ctx = context.Background()

func setup(t testing.TB) *Service {
	t.Helper()
	s := New(dbtest.New(t))
	for _, in := range []domain.NewPrincipal{
		{Name: "adam", DisplayName: "Adam", Profile: domain.ProfileAdult, IsOwner: true, HomeRole: domain.RoleHomeAdmin},
		{Name: "eva", DisplayName: "Eva", Profile: domain.ProfileAdult, HomeRole: domain.RoleHomeReader},
		{Name: "matysek", DisplayName: "Matýsek", Profile: domain.ProfileChild, Guardians: []string{"adam", "eva"}},
		{Name: "mikrofon", DisplayName: "Mikrofon", Profile: domain.ProfileVoice},
		{Name: "robot", Profile: domain.ProfileService},
	} {
		if _, err := s.CreatePrincipal(ctx, nil, in); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func login(t testing.TB, s *Service, name string) (string, *domain.Identity) {
	t.Helper()
	invite, _, err := s.CreateInvite(ctx, nil, name, 0)
	if err != nil {
		t.Fatal(err)
	}
	token, id, err := s.AcceptInvite(ctx, invite, pw, domain.AudiencePrivate)
	if err != nil {
		t.Fatal(err)
	}
	return token, id
}

func grants(id *domain.Identity) string {
	var out []string
	for _, a := range id.Access {
		out = append(out, a.Space.Slug+"="+string(a.Role))
	}
	return strings.Join(out, " ")
}

func want(t *testing.T, err error, code *domain.Error) {
	t.Helper()
	if !errors.Is(err, code) {
		t.Fatalf("got %v, want %s", err, code.Code)
	}
}

func TestDefaultGrants(t *testing.T) {
	s := setup(t)
	for name, expected := range map[string]string{
		"adam":     "family=parent home=home_admin parents=parent private:adam=owner child:matysek=guardian",
		"matysek":  "child:matysek=child_reader family=member private:matysek=owner",
		"mikrofon": "family=voice",
		"robot":    "",
	} {
		_, id := login(t, s, name)
		got := strings.Fields(grants(id))
		exp := strings.Fields(expected)
		if len(got) != len(exp) {
			t.Fatalf("%s: %v want %v", name, got, exp)
		}
		for _, e := range exp {
			if !strings.Contains(grants(id), e) {
				t.Fatalf("%s: missing %s in %v", name, e, got)
			}
		}
	}
}

func TestParallelIdentitiesAndRevocation(t *testing.T) {
	s := setup(t)
	_, adam := login(t, s, "adam")
	tokens := map[string]string{}
	var conns = map[string]domain.Connection{}
	for _, n := range []string{"adam", "eva"} {
		tok, c, err := s.CreatePAT(ctx, nil, n, "test")
		if err != nil {
			t.Fatal(err)
		}
		tokens[n], conns[n] = tok, c
	}
	var wg sync.WaitGroup
	for i := range 40 {
		name := []string{"adam", "eva"}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := s.Authenticate(ctx, tokens[name], domain.AudiencePrivate)
			if err != nil || id.Principal.Name != name {
				t.Errorf("%s: %v %v", name, id, err)
			}
		}()
	}
	wg.Wait()

	// PAT never works on the public listener.
	_, err := s.Authenticate(ctx, tokens["eva"], domain.AudiencePublic)
	want(t, err, domain.ErrUnauthorized)

	// Removing a grant and revoking the connection are effective at once.
	if err := s.RevokeGrant(ctx, adam, "eva", "home"); err != nil {
		t.Fatal(err)
	}
	id, _ := s.Authenticate(ctx, tokens["eva"], domain.AudiencePrivate)
	if strings.Contains(grants(id), "home=") {
		t.Fatal("grant still present")
	}
	if err := s.RevokeConnection(ctx, adam, conns["eva"].ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.Authenticate(ctx, tokens["eva"], domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)

	// A foreign, non-owner caller cannot revoke, and cannot tell it exists.
	_, eva := login(t, s, "eva")
	want(t, s.RevokeConnection(ctx, eva, conns["adam"].ID), domain.ErrNotFound)
	want(t, s.RevokeConnection(ctx, eva, "nonsense"), domain.ErrNotFound)
	_, err = s.ListConnections(ctx, eva, "adam")
	want(t, err, domain.ErrForbidden)
}

func TestAdministrationRules(t *testing.T) {
	s := setup(t)
	_, adam := login(t, s, "adam")
	_, eva := login(t, s, "eva")

	_, err := s.ListPrincipals(ctx, eva)
	want(t, err, domain.ErrForbidden)
	want(t, s.Grant(ctx, eva, "eva", "home", domain.RoleHomeAdmin), domain.ErrForbidden)
	// The installation owner cannot reach into somebody's private space.
	want(t, s.Grant(ctx, adam, "adam", "private:eva", domain.RoleOwner), domain.ErrInvalid)
	want(t, s.Grant(ctx, nil, "matysek", "parents", domain.RoleParent), domain.ErrInvalid)
	want(t, s.Grant(ctx, nil, "mikrofon", "family", domain.RoleParent), domain.ErrInvalid)
	// Nor take over an enrolled account by inviting it from the browser.
	_, _, err = s.CreateInvite(ctx, adam, "eva", 0)
	want(t, err, domain.ErrForbidden)
	_, _, err = s.CreatePAT(ctx, adam, "eva", "x")
	want(t, err, domain.ErrForbidden)
	// An owner's API token is not enough to administer.
	pat, _, _ := s.CreatePAT(ctx, adam, "adam", "cli")
	viaPAT, _ := s.Authenticate(ctx, pat, domain.AudiencePrivate)
	want(t, s.SetAllowedTools(ctx, viaPAT, "eva", []string{}), domain.ErrForbidden)

	// Work space is created on demand.
	if err := s.Grant(ctx, adam, "adam", "work", domain.RoleWorkReader); err != nil {
		t.Fatal(err)
	}

	// Consent: a space right, not an installation-owner right.
	want(t, s.SetCloudConsent(ctx, adam, "private:eva", true), domain.ErrNotFound)
	want(t, s.SetCloudConsent(ctx, eva, "home", true), domain.ErrForbidden)
	if err := s.SetCloudConsent(ctx, eva, "private:eva", true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCloudConsent(ctx, eva, "family", true); err != nil {
		t.Fatal(err)
	}

	// Last active owner stays.
	want(t, s.SetPrincipalStatus(ctx, adam, "adam", "disabled"), domain.ErrStateConflict)

	// Disabling revokes connections; enabling does not bring them back.
	tok, _, _ := s.CreatePAT(ctx, nil, "eva", "x")
	if err := s.SetPrincipalStatus(ctx, adam, "eva", "disabled"); err != nil {
		t.Fatal(err)
	}
	_, err = s.Authenticate(ctx, tok, domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)
	_, _, err = s.Login(ctx, "eva", pw, domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)
	if err := s.SetPrincipalStatus(ctx, adam, "eva", "active"); err != nil {
		t.Fatal(err)
	}
	_, err = s.Authenticate(ctx, tok, domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)
}

func TestLoginLockoutAndSessions(t *testing.T) {
	s := setup(t)
	token, _ := login(t, s, "eva")
	for _, name := range []string{"eva", "nikdo"} {
		for range lockAfter {
			_, _, err := s.Login(ctx, name, "spatne-heslo-spatne", domain.AudiencePrivate)
			want(t, err, domain.ErrUnauthorized)
		}
		_, _, err := s.Login(ctx, name, pw, domain.AudiencePrivate)
		want(t, err, domain.ErrRateLimited)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE local_credentials SET locked_until=now()`); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := s.Login(ctx, "eva", pw, domain.AudiencePrivate)
	if err != nil || fresh == token {
		t.Fatal(err)
	}
	// A session is bound to its listener, expires and can be logged out.
	_, err = s.Authenticate(ctx, fresh, domain.AudiencePublic)
	want(t, err, domain.ErrUnauthorized)
	if err := s.Logout(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	_, err = s.Authenticate(ctx, fresh, domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)
	if _, err := s.pool.Exec(ctx, `UPDATE tokens SET expires_at=now()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	_, err = s.Authenticate(ctx, token, domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)
}

func TestParallelGuessesCannotOutrunLockout(t *testing.T) {
	s := setup(t)
	login(t, s, "eva")
	var wg sync.WaitGroup
	var mu sync.Mutex
	checked := 0
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := s.Login(ctx, "eva", "spatne-heslo-spatne", domain.AudiencePrivate)
			if errors.Is(err, domain.ErrUnauthorized) {
				mu.Lock()
				checked++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if checked > lockAfter {
		t.Fatalf("%d passwords were checked", checked)
	}
}

func TestInvites(t *testing.T) {
	s := setup(t)
	old, _, _ := s.CreateInvite(ctx, nil, "eva", 0)
	invite, expires, err := s.CreateInvite(ctx, nil, "eva", 0)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(expires); d < 29*time.Minute || d > 31*time.Minute {
		t.Fatal("ttl", d)
	}
	_, err = s.InviteInfo(ctx, old)
	want(t, err, domain.ErrNotFound)
	_, _, err = s.AcceptInvite(ctx, invite, "kratke", domain.AudiencePrivate)
	want(t, err, domain.ErrInvalid)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = s.AcceptInvite(ctx, invite, pw, domain.AudiencePrivate)
		}()
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatal("exactly one accept must win:", errs)
	}

	expired, _, _ := s.CreateInvite(ctx, nil, "adam", 0)
	_, _ = s.pool.Exec(ctx, `UPDATE invites SET expires_at=now()-interval '1 second'`)
	_, _, err = s.AcceptInvite(ctx, expired, pw, domain.AudiencePrivate)
	want(t, err, domain.ErrNotFound)

	// External linking is atomic and never reassigns a subject.
	a, _, _ := s.CreateInvite(ctx, nil, "adam", 0)
	if _, _, err := s.AcceptInviteExternal(ctx, HashToken(a), "https://idp.example", "sub-1", domain.AudiencePrivate); err != nil {
		t.Fatal(err)
	}
	b, _, _ := s.CreateInvite(ctx, nil, "eva", 0)
	_, _, err = s.AcceptInviteExternal(ctx, HashToken(b), "https://idp.example", "sub-1", domain.AudiencePrivate)
	want(t, err, domain.ErrStateConflict)
	if _, err := s.InviteInfo(ctx, b); err != nil {
		t.Fatal("failed link must not consume the invite:", err)
	}
	_, id, err := s.LoginExternal(ctx, "https://idp.example", "sub-1", domain.AudiencePrivate)
	if err != nil || id.Principal.Name != "adam" {
		t.Fatal(id, err)
	}
	_, _, err = s.LoginExternal(ctx, "https://idp.example", "unknown", domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)
}

func TestSecretsAreOnlyHashed(t *testing.T) {
	s := setup(t)
	token, _ := login(t, s, "eva")
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM audit WHERE outcome LIKE '%'||$1||'%' OR object_id LIKE '%'||$1||'%'`, token).Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	var hash string
	_ = s.pool.QueryRow(ctx, `SELECT password_hash FROM local_credentials LIMIT 1`).Scan(&hash)
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatal(hash)
	}
}

func TestPublicGuessesNeverLockPrivateLogin(t *testing.T) {
	s := setup(t)
	login(t, s, "eva")
	for _, name := range []string{"eva", "nikdo"} {
		for range lockAfter {
			_, _, err := s.Login(ctx, name, "spatne-heslo-spatne", domain.AudiencePublic)
			want(t, err, domain.ErrUnauthorized)
		}
		_, _, err := s.Login(ctx, name, pw, domain.AudiencePublic)
		want(t, err, domain.ErrRateLimited)
	}
	if _, _, err := s.Login(ctx, "eva", pw, domain.AudiencePrivate); err != nil {
		t.Fatal("public guesses locked the home login:", err)
	}
	// A successful login at home does not lift the public pause either.
	_, _, err := s.Login(ctx, "eva", pw, domain.AudiencePublic)
	want(t, err, domain.ErrRateLimited)
	// Unknown names behave the same way on both sides.
	_, _, err = s.Login(ctx, "nikdo", pw, domain.AudiencePrivate)
	want(t, err, domain.ErrUnauthorized)
}

// accesses gives a principal one of everything that could keep an intruder in.
func accesses(t *testing.T, s *Service, name string) map[string]string {
	t.Helper()
	session, id := login(t, s, name)
	pat, _, err := s.CreatePAT(ctx, nil, name, "cli")
	if err != nil {
		t.Fatal(err)
	}
	oauthToken := NewToken("huba_")
	for _, q := range []string{
		`INSERT INTO oauth_clients(id,name,redirect_uris) VALUES('c1','x','{http://localhost/cb}') ON CONFLICT DO NOTHING`,
	} {
		if _, err := s.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	var conn string
	if err := s.pool.QueryRow(ctx, `INSERT INTO connections(principal_id,kind,client_id,client_name,audience)
		VALUES($1,'oauth','c1','x','private') RETURNING id::text`, id.Principal.ID).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO tokens(token_hash,connection_id,kind) VALUES($1,$2,'access')`, HashToken(oauthToken), conn); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO identity_links(issuer,subject,principal_id) VALUES('https://idp.example',$1,$2)`,
		"old-"+name, id.Principal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO oauth_codes(code_hash,client_id,principal_id,redirect_uri,code_challenge,resource,scope,audience,expires_at)
		VALUES($1,'c1',$2,'x','x','x','x','private',now()+interval '1 minute')`, HashToken("code-"+name), id.Principal.ID); err != nil {
		t.Fatal(err)
	}
	return map[string]string{"session": session, "pat": pat, "oauth": oauthToken}
}

func TestRecoveryCutsEveryOldAccess(t *testing.T) {
	for _, external := range []bool{false, true} {
		s := setup(t)
		old := accesses(t, s, "eva")
		other := accesses(t, s, "adam")
		invite, _, err := s.CreateInvite(ctx, nil, "eva", 0)
		if err != nil {
			t.Fatal(err)
		}
		if reset, err := s.InviteResetsAccess(ctx, invite); err != nil || !reset {
			t.Fatal(reset, err)
		}
		if external {
			_, _, err = s.AcceptInviteExternal(ctx, HashToken(invite), "https://idp.example", "new-eva", domain.AudiencePrivate)
		} else {
			_, _, err = s.AcceptInvite(ctx, invite, "uplne-nove-heslo-2", domain.AudiencePrivate)
		}
		if err != nil {
			t.Fatal(err)
		}
		for kind, token := range old {
			if _, err := s.Authenticate(ctx, token, domain.AudiencePrivate); !errors.Is(err, domain.ErrUnauthorized) {
				t.Error("still valid after recovery:", kind)
			}
		}
		for kind, token := range other {
			if _, err := s.Authenticate(ctx, token, domain.AudiencePrivate); err != nil {
				t.Error("recovery hit somebody else:", kind)
			}
		}
		_, _, err = s.LoginExternal(ctx, "https://idp.example", "old-eva", domain.AudiencePrivate)
		want(t, err, domain.ErrUnauthorized)
		// The old password is gone whichever way the account was recovered.
		_, _, err = s.Login(ctx, "eva", pw, domain.AudiencePrivate)
		want(t, err, domain.ErrUnauthorized)
		var codes int
		if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM oauth_codes c JOIN principals p ON p.id=c.principal_id
			WHERE p.name='eva'`).Scan(&codes); err != nil || codes != 0 {
			t.Fatal("pending codes", codes, err)
		}
	}
}

// A request that was authenticated just before the recovery must not leave a
// new credential behind.
func TestRecoveredSessionIssuesNothing(t *testing.T) {
	s := setup(t)
	accesses(t, s, "eva")
	_, stale, err := s.Login(ctx, "eva", pw, domain.AudiencePrivate)
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := s.CreateInvite(ctx, nil, "eva", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AcceptInvite(ctx, invite, "uplne-nove-heslo-2", domain.AudiencePrivate); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.CreatePAT(ctx, stale, "eva", "late")
	want(t, err, domain.ErrUnauthorized)

	// The same for an owner, whose session could otherwise invite people, and
	// an invite issued just before the recovery is void after it.
	accesses(t, s, "adam")
	_, stale, err = s.Login(ctx, "adam", pw, domain.AudiencePrivate)
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err = s.CreateInvite(ctx, nil, "adam", 0)
	if err != nil {
		t.Fatal(err)
	}
	planted := NewToken("hubi_")
	if _, err := s.pool.Exec(ctx, `INSERT INTO invites(token_hash,principal_id,expires_at)
		SELECT $1,id,now()+interval '1 hour' FROM principals WHERE name='adam'`, HashToken(planted)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AcceptInvite(ctx, invite, "uplne-nove-heslo-2", domain.AudiencePrivate); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.CreateInvite(ctx, stale, "adam", 0)
	want(t, err, domain.ErrUnauthorized)
	_, err = s.InviteInfo(ctx, planted)
	want(t, err, domain.ErrNotFound)
}

func TestFirstEnrolmentKeepsExistingTokens(t *testing.T) {
	s := setup(t)
	pat, _, err := s.CreatePAT(ctx, nil, "eva", "cli")
	if err != nil {
		t.Fatal(err)
	}
	invite, _, _ := s.CreateInvite(ctx, nil, "eva", 0)
	if reset, err := s.InviteResetsAccess(ctx, invite); err != nil || reset {
		t.Fatal(reset, err)
	}
	if _, _, err := s.AcceptInvite(ctx, invite, pw, domain.AudiencePrivate); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, pat, domain.AudiencePrivate); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkAuthenticate(b *testing.B) {
	s := setup(b)
	token, _, err := s.CreatePAT(ctx, nil, "adam", "bench")
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, err := s.Authenticate(ctx, token, domain.AudiencePrivate); err != nil {
			b.Fatal(err)
		}
	}
}

// The password asked again for a sensitive step counts like a login.
func TestVerifyPassword(t *testing.T) {
	s := setup(t)
	_, adam := login(t, s, "adam")
	_, eva := login(t, s, "eva")
	if err := s.VerifyPassword(ctx, adam, pw, domain.AudiencePrivate); err != nil {
		t.Fatal(err)
	}
	want(t, s.VerifyPassword(ctx, adam, "spatne-heslo-spatne", domain.AudiencePrivate), domain.ErrUnauthorized)
	other := *eva
	other.Principal.ID = adam.Principal.ID
	want(t, s.VerifyPassword(ctx, &other, pw, domain.AudiencePrivate), domain.ErrUnauthorized)
	locked := false
	for range 2 * lockAfter {
		if errors.Is(s.VerifyPassword(ctx, adam, "spatne-heslo-spatne", domain.AudiencePrivate), domain.ErrRateLimited) {
			locked = true
		}
	}
	if !locked {
		t.Fatal("guessing is not limited")
	}
	want(t, s.VerifyPassword(ctx, adam, pw, domain.AudiencePrivate), domain.ErrRateLimited)
}

// An owner without a password confirms a sensitive step by having just signed in.
func TestExternalSignIn(t *testing.T) {
	s := setup(t)
	_, adam := login(t, s, "adam")
	if external, _, err := s.ExternalSignIn(ctx, adam); err != nil || external {
		t.Fatal("password account", external, err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM local_credentials WHERE principal_id=$1`, adam.Principal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO identity_links(issuer,subject,principal_id) VALUES('https://idp.example','sub-a',$1)`, adam.Principal.ID); err != nil {
		t.Fatal(err)
	}
	signIn := func() (string, *domain.Identity) {
		t.Helper()
		token, id, err := s.LoginExternal(ctx, "https://idp.example", "sub-a", domain.AudiencePrivate)
		if err != nil {
			t.Fatal(err)
		}
		return token, id
	}
	check := func(id *domain.Identity, recent bool) {
		t.Helper()
		external, got, err := s.ExternalSignIn(ctx, id)
		if err != nil || !external || got != recent {
			t.Fatal(external, got, err)
		}
	}
	token, id := signIn()
	check(id, true)
	// The provider did not ask the person again.
	if err := s.MarkStaleSignIn(ctx, token); err != nil {
		t.Fatal(err)
	}
	check(id, false)
	_, id = signIn()
	if _, err := s.pool.Exec(ctx, `UPDATE connections SET created_at=now()-interval '6 minutes' WHERE id=$1`, id.ConnectionID); err != nil {
		t.Fatal(err)
	}
	check(id, false)
}
