package memory

import (
	"fmt"

	"familyhub/internal/domain"
)

// scope is the caller's rights as sets of space IDs. It is derived from the
// identity of the current request only; nothing is cached.
type scope struct {
	me       string
	full     []string // every record (proposals still restricted)
	parent   []string // also proposals of others
	writable []string
	voice    []string // only active records published for voice
}

func newScope(id *domain.Identity) scope {
	s := scope{me: id.Principal.ID, full: []string{}, parent: []string{}, writable: []string{}, voice: []string{}}
	for _, a := range id.Access {
		if a.Role == domain.RolePanel || id.Principal.Profile == domain.ProfilePanel {
			continue // a wall panel never shows notes
		}
		sid := a.Space.ID
		// A shared microphone is limited to published family records whatever it was granted.
		if a.VoiceOnly() || id.Principal.Profile == domain.ProfileVoice {
			if a.Space.Kind == domain.SpaceFamily {
				s.voice = append(s.voice, sid)
			}
			continue
		}
		s.full = append(s.full, sid)
		if a.Role == domain.RoleParent {
			s.parent = append(s.parent, sid)
		}
		if a.CanWrite() {
			s.writable = append(s.writable, sid)
		}
	}
	return s
}

// visible is the only visibility rule. Every query applies it in WHERE, before
// matching, ranking, counting or loading. Expired records are reachable only
// with showExpired, and then only by those who can write them.
func (s scope) visible(showExpired bool) (string, []any) {
	sql := `m.deleted_at IS NULL
		AND ((m.space_id = ANY($1::uuid[]) AND (m.status = 'active' OR m.author_id = $2::uuid OR m.space_id = ANY($3::uuid[])))
		  OR (m.space_id = ANY($4::uuid[]) AND m.voice_allowed AND m.status = 'active'))`
	args := []any{s.full, s.me, s.parent, s.voice}
	if !showExpired {
		return sql + ` AND (m.valid_until IS NULL OR m.valid_until > now())`, args
	}
	args = append(args, s.writable)
	return sql + fmt.Sprintf(` AND (m.valid_until IS NULL OR m.valid_until > now() OR m.space_id = ANY($%d::uuid[]))`, len(args)), args
}
