package memory

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/audit"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

const (
	statusActive   = "active"
	statusProposed = "proposed"
	maxSourceRunes = 500
)

var errVoiceRight = domain.ErrForbidden.WithMessage(i18n.T("Čtení hlasem povoluje jen rodič u rodinného záznamu, a to po přihlášení ve webové správě."))

func checkText(text string) (string, error) {
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return "", domain.ErrInvalid.WithMessage(i18n.T("Text obsahuje neplatné znaky."))
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", domain.ErrInvalid.WithMessage(i18n.T("Text nesmí být prázdný."))
	}
	if utf8.RuneCountInString(text) > domain.MaxMemoryRunes {
		return "", domain.ErrTooLarge.WithMessage(i18n.T("Text je delší než 8000 znaků."))
	}
	return text, nil
}

// mayPublishVoice: only a parent, only in the family space and only in a browser
// session. Widening the audience is a decision a person confirms in the UI, so
// no MCP client or token may do it while saving, updating or sharing.
func mayPublishVoice(id *domain.Identity, spaceID string) bool {
	a, ok := id.RoleIn(spaceID)
	return ok && id.ConnectionKind == domain.ConnSession && a.Role == domain.RoleParent && a.Space.Kind == domain.SpaceFamily && id.Principal.Profile != domain.ProfileVoice
}

// lockForWrite loads and locks a record the caller may change: writers of the
// space, or the author while it is still a proposal.
func lockForWrite(ctx context.Context, tx pgx.Tx, id *domain.Identity, memoryID string) (domain.Memory, error) {
	sc := newScope(id)
	m, err := load(ctx, tx, sc, memoryID, "FOR UPDATE OF m")
	if err != nil {
		return m, err
	}
	ownProposal := m.Status == statusProposed && m.AuthorID == sc.me && slices.Contains(sc.full, m.SpaceID)
	if !ownProposal && !slices.Contains(sc.writable, m.SpaceID) {
		return m, domain.ErrForbidden
	}
	return m, nil
}

// insert stores a new record and returns it as the caller sees it.
func insert(ctx context.Context, tx pgx.Tx, id *domain.Identity, spaceID, text, source, status string, validUntil *time.Time, voice bool) (domain.Memory, error) {
	var newID string
	if err := tx.QueryRow(ctx, `INSERT INTO memories(space_id,author_id,text,source,status,valid_until,voice_allowed,search,words)
		VALUES($1,$2,$3,$4,$5,$6,$7,array_to_tsvector($8::text[]),$9) RETURNING id`,
		spaceID, id.Principal.ID, text, source, status, validUntil, voice, czech.Vector(text), czech.Index(text)).Scan(&newID); err != nil {
		return domain.Memory{}, err
	}
	if err := audit.Write(ctx, tx, id, "memory.save", "memory", newID, "ok"); err != nil {
		return domain.Memory{}, err
	}
	return reload(ctx, tx, newID)
}

// reload reads a record the current transaction has just written.
func reload(ctx context.Context, tx pgx.Tx, memoryID string) (domain.Memory, error) {
	m, err := scanMemory(tx.QueryRow(ctx, `SELECT `+columns+` FROM memories m`+joins+`WHERE m.id=$1`, memoryID))
	if err != nil {
		return m, err
	}
	m.Recipients, err = recipientsOf(ctx, tx, m)
	return m, err
}

func (s *Service) Save(ctx context.Context, id *domain.Identity, in domain.MemoryInput) (m domain.Memory, err error) {
	defer s.finish(ctx, id, "memory.save", "memory", "", &err)
	if id == nil {
		return m, domain.ErrUnauthorized
	}
	if id.Principal.Profile == domain.ProfileVoice {
		return m, domain.ErrForbidden
	}
	a, err := id.ResolveSpace(in.Space)
	if err != nil {
		return m, err
	}
	status := statusActive
	switch {
	case a.CanWrite():
	case a.CanPropose() && a.Space.Kind == domain.SpaceFamily:
		status = statusProposed
	default:
		return m, domain.ErrForbidden
	}
	if in.VoiceAllowed && !mayPublishVoice(id, a.Space.ID) {
		return m, errVoiceRight
	}
	text, err := checkText(in.Text)
	if err != nil {
		return m, err
	}
	if !utf8.ValidString(in.Source) || strings.ContainsRune(in.Source, 0) || utf8.RuneCountInString(in.Source) > maxSourceRunes {
		return m, domain.ErrInvalid.WithMessage(i18n.T("Neplatný nebo příliš dlouhý zdroj."))
	}
	if in.ValidUntil != nil && !in.ValidUntil.After(time.Now()) {
		return m, domain.ErrInvalid.WithMessage(i18n.T("Platnost musí končit v budoucnosti."))
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		m, err = insert(ctx, tx, id, a.Space.ID, text, strings.TrimSpace(in.Source), status, in.ValidUntil, in.VoiceAllowed)
		return err
	})
	if err != nil {
		return domain.Memory{}, err
	}
	return m, nil
}

// Update changes a record. A changed text withdraws voice publication unless the
// patch asks for it again: what was approved for reading aloud was the old text.
func (s *Service) Update(ctx context.Context, id *domain.Identity, memoryID string, p domain.MemoryPatch) (m domain.Memory, err error) {
	defer s.finish(ctx, id, "memory.update", "memory", memoryID, &err)
	if id == nil {
		return m, domain.ErrUnauthorized
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		cur, err := lockForWrite(ctx, tx, id, memoryID)
		if err != nil {
			return err
		}
		if cur.Version != p.Version {
			return domain.ErrVersionConflict
		}
		if p.Text == nil && p.ValidUntil == nil && !p.ClearValid && p.VoiceAllowed == nil {
			return domain.ErrInvalid.WithMessage(i18n.T("Není co měnit."))
		}
		if p.ValidUntil != nil && p.ClearValid {
			return domain.ErrInvalid.WithMessage(i18n.T("Platnost nelze zároveň nastavit i zrušit."))
		}
		text, valid, voice := cur.Text, cur.ValidUntil, cur.VoiceAllowed
		if p.Text != nil {
			if text, err = checkText(*p.Text); err != nil {
				return err
			}
			if text != cur.Text {
				voice = false
			}
		}
		if p.VoiceAllowed != nil {
			if *p.VoiceAllowed && !mayPublishVoice(id, cur.SpaceID) {
				return errVoiceRight
			}
			voice = *p.VoiceAllowed
		}
		if p.ValidUntil != nil {
			valid = p.ValidUntil
		}
		if p.ClearValid {
			valid = nil
		}
		if _, err := tx.Exec(ctx, `UPDATE memories SET text=$2, valid_until=$3, voice_allowed=$4,
			search=array_to_tsvector($5::text[]), words=$6, version=version+1, updated_at=now() WHERE id=$1`,
			cur.ID, text, valid, voice, czech.Vector(text), czech.Index(text)); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, id, "memory.update", "memory", cur.ID, "ok"); err != nil {
			return err
		}
		m, err = reload(ctx, tx, cur.ID)
		return err
	})
	if err != nil {
		return domain.Memory{}, err
	}
	return m, nil
}

// erase removes the content in the same transaction; only an empty tombstone stays.
func erase(ctx context.Context, tx pgx.Tx, memoryID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM attachments WHERE memory_id=$1`, memoryID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE memories SET text='', source='', search=''::tsvector, words=NULL, voice_allowed=false,
		valid_until=NULL, version=version+1, updated_at=now(), deleted_at=now() WHERE id=$1`, memoryID)
	return err
}

func (s *Service) Delete(ctx context.Context, id *domain.Identity, memoryID string, version int) (err error) {
	defer s.finish(ctx, id, "memory.delete", "memory", memoryID, &err)
	if id == nil {
		return domain.ErrUnauthorized
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		cur, err := lockForWrite(ctx, tx, id, memoryID)
		if err != nil {
			return err
		}
		if cur.Version != version {
			return domain.ErrVersionConflict
		}
		if err := erase(ctx, tx, cur.ID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, id, "memory.delete", "memory", cur.ID, "ok")
	})
}

var sharedFrom = map[domain.SpaceKind]string{
	domain.SpacePrivate: i18n.T("sdíleno ze soukromého prostoru"),
	domain.SpaceParents: i18n.T("sdíleno z prostoru rodičů"),
	domain.SpaceFamily:  i18n.T("sdíleno z rodinného prostoru"),
	domain.SpaceHome:    i18n.T("sdíleno z prostoru domácnosti"),
	domain.SpaceChild:   i18n.T("sdíleno z dětského prostoru"),
	domain.SpaceWork:    i18n.T("sdíleno z pracovního prostoru"),
}

// Share creates a new record from text the user supplied. The caller must be
// able to write both spaces: reading alone never allows widening the audience.
// Attachments are not copied.
func (s *Service) Share(ctx context.Context, id *domain.Identity, memoryID string, in domain.ShareInput) (m domain.Memory, err error) {
	defer s.finish(ctx, id, "memory.share", "memory", memoryID, &err)
	if id == nil {
		return m, domain.ErrUnauthorized
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		sc := newScope(id)
		src, err := load(ctx, tx, sc, memoryID, "FOR SHARE OF m")
		if err != nil {
			return err
		}
		if !slices.Contains(sc.writable, src.SpaceID) {
			return domain.ErrForbidden
		}
		if !in.Confirmed {
			return domain.ErrInvalid.WithMessage(i18n.T("Sdílení je potřeba potvrdit po zobrazení příjemců."))
		}
		if strings.TrimSpace(in.TargetSpace) == "" {
			return domain.ErrInvalid.WithMessage(i18n.T("Vyberte cílový prostor."))
		}
		target, err := id.ResolveSpace(in.TargetSpace)
		if err != nil {
			return err
		}
		if !target.CanWrite() {
			return domain.ErrForbidden
		}
		if target.Space.ID == src.SpaceID {
			return domain.ErrInvalid.WithMessage(i18n.T("Cílový prostor je stejný jako zdrojový."))
		}
		if in.VoiceAllowed && !mayPublishVoice(id, target.Space.ID) {
			return errVoiceRight
		}
		text, err := checkText(in.Text)
		if err != nil {
			return err
		}
		a, ok := id.RoleIn(src.SpaceID)
		if !ok {
			return domain.ErrNotFound
		}
		if err := audit.Write(ctx, tx, id, "memory.share", "memory", src.ID, "ok"); err != nil {
			return err
		}
		m, err = insert(ctx, tx, id, target.Space.ID, text, sharedFrom[a.Space.Kind], statusActive, src.ValidUntil, in.VoiceAllowed)
		return err
	})
	if err != nil {
		return domain.Memory{}, err
	}
	return m, nil
}

func (s *Service) Recipients(ctx context.Context, id *domain.Identity, space string, voice bool) (names []string, err error) {
	defer s.finish(ctx, id, "memory.recipients", "space", "", &err)
	if id == nil {
		return nil, domain.ErrUnauthorized
	}
	a, err := id.ResolveSpace(space)
	if err != nil {
		return nil, err
	}
	// ResolveSpace("voice") reports the voice role even for parents.
	own, ok := id.RoleIn(a.Space.ID)
	if !ok {
		return nil, domain.ErrNotFound
	}
	if own.VoiceOnly() || id.Principal.Profile == domain.ProfileVoice {
		return nil, domain.ErrForbidden
	}
	voice = (voice || a.VoiceOnly()) && a.Space.Kind == domain.SpaceFamily
	return recipients(ctx, s.pool, a.Space.ID, own.CanPropose(), id.Principal.ID, voice)
}

func (s *Service) DecideProposed(ctx context.Context, id *domain.Identity, memoryID string, version int, accept bool) (err error) {
	defer s.finish(ctx, id, "memory.decide", "memory", memoryID, &err)
	if id == nil {
		return domain.ErrUnauthorized
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		sc := newScope(id)
		cur, err := load(ctx, tx, sc, memoryID, "FOR UPDATE OF m")
		if err != nil {
			return err
		}
		if !slices.Contains(sc.parent, cur.SpaceID) {
			return domain.ErrForbidden
		}
		if cur.Status != statusProposed {
			return domain.ErrStateConflict
		}
		// The row is locked, so the decision applies to exactly what was shown.
		if cur.Version != version {
			return domain.ErrVersionConflict
		}
		op := "memory.reject"
		if accept {
			op = "memory.accept"
			_, err = tx.Exec(ctx, `UPDATE memories SET status='active', version=version+1, updated_at=now() WHERE id=$1`, cur.ID)
		} else {
			err = erase(ctx, tx, cur.ID)
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, id, op, "memory", cur.ID, "ok")
	})
}
