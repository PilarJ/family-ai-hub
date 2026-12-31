package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"unicode"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

const maxFilenameRunes = 100

const attachmentColumns = `a.id, a.memory_id, a.filename, a.content_type, a.size, a.sha256, a.created_at`

func scanAttachment(row pgx.Row, extra ...any) (a domain.Attachment, err error) {
	err = row.Scan(append([]any{&a.ID, &a.MemoryID, &a.Filename, &a.ContentType, &a.Size, &a.SHA256, &a.CreatedAt}, extra...)...)
	a.CreatedAt = a.CreatedAt.UTC()
	return a, err
}

// cleanFilename keeps a harmless base name usable in Content-Disposition.
func cleanFilename(name string) string {
	name = path.Base(strings.ReplaceAll(strings.ToValidUTF8(name, ""), `\`, "/"))
	name = strings.Map(func(r rune) rune {
		// Control and format characters include CR, LF and direction overrides.
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || strings.ContainsRune(`/<>:"|?*;`, r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimLeft(strings.TrimSpace(name), ".")
	if r := []rune(name); len(r) > maxFilenameRunes {
		name = string(r[len(r)-maxFilenameRunes:]) // keeps the extension
	}
	if name == "" {
		return i18n.T("priloha")
	}
	return name
}

// AddAttachment stores a file. The declared content type is ignored in favour of
// the sniffed one; callers must serve attachments as downloads.
func (s *Service) AddAttachment(ctx context.Context, id *domain.Identity, memoryID, filename, _ string, r io.Reader) (out domain.Attachment, err error) {
	defer s.finish(ctx, id, "memory.attachment.add", "memory", memoryID, &err)
	if id == nil {
		return out, domain.ErrUnauthorized
	}
	data, err := io.ReadAll(io.LimitReader(r, domain.MaxAttachmentBytes+1))
	if err != nil {
		return out, domain.ErrInvalid.WithMessage(i18n.T("Soubor se nepodařilo načíst."))
	}
	if len(data) > domain.MaxAttachmentBytes {
		return out, domain.ErrTooLarge.WithMessage(i18n.T("Příloha může mít nejvýše 5 MiB."))
	}
	sum := sha256.Sum256(data)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		m, err := lockForWrite(ctx, tx, id, memoryID)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			return domain.ErrInvalid.WithMessage(i18n.T("Soubor je prázdný."))
		}
		out, err = scanAttachment(tx.QueryRow(ctx, `INSERT INTO attachments AS a(memory_id,filename,content_type,size,sha256,data)
			VALUES($1,$2,$3,$4,$5,$6) RETURNING `+attachmentColumns,
			m.ID, cleanFilename(filename), http.DetectContentType(data), len(data), hex.EncodeToString(sum[:]), data))
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, id, "memory.attachment.add", "attachment", out.ID, "ok")
	})
	if err != nil {
		return domain.Attachment{}, err
	}
	return out, nil
}

func (s *Service) ListAttachments(ctx context.Context, id *domain.Identity, memoryID string) (out []domain.Attachment, err error) {
	defer s.finish(ctx, id, "memory.attachment.list", "memory", memoryID, &err)
	if id == nil {
		return nil, domain.ErrUnauthorized
	}
	sc := newScope(id)
	m, err := load(ctx, s.pool, sc, memoryID, "")
	if err != nil {
		return nil, err
	}
	// Voice approval covers the text only, not even the names of files.
	if !slices.Contains(sc.full, m.SpaceID) {
		return []domain.Attachment{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+attachmentColumns+` FROM attachments a WHERE a.memory_id=$1 ORDER BY a.created_at, a.id`, m.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Attachment, error) { return scanAttachment(r) })
}

func (s *Service) GetAttachment(ctx context.Context, id *domain.Identity, attachmentID string) (out domain.Attachment, data []byte, err error) {
	defer s.finish(ctx, id, "memory.attachment.get", "attachment", attachmentID, &err)
	if id == nil {
		return out, nil, domain.ErrUnauthorized
	}
	if !uuidRE.MatchString(attachmentID) {
		return out, nil, domain.ErrNotFound
	}
	sc := newScope(id)
	sc.voice = []string{} // voice approval covers the text only
	where, args := sc.visible(true)
	args = append(args, attachmentID)
	out, err = scanAttachment(s.pool.QueryRow(ctx, `SELECT `+attachmentColumns+`, a.data FROM attachments a
		JOIN memories m ON m.id = a.memory_id WHERE `+where+` AND a.id = $6::uuid`, args...), &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Attachment{}, nil, domain.ErrNotFound
	}
	if err != nil {
		return domain.Attachment{}, nil, err
	}
	if err := audit.Write(ctx, s.pool, id, "memory.attachment.get", "attachment", out.ID, "ok"); err != nil {
		return domain.Attachment{}, nil, err
	}
	return out, data, nil
}
