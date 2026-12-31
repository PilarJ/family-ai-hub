// Package domain holds the shared vocabulary of the hub: entities, access
// rules, service contracts and wire types. It has no I/O.
package domain

import (
	"errors"
	"net/http"

	"familyhub/internal/i18n"
)

// Error is the only error type that may cross a public interface. Message is
// Czech, safe to show to the user and never contains secrets or note text.
type Error struct {
	Code    string `json:"code"`
	Status  int    `json:"-"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Is makes errors.Is compare by code, so WithMessage copies still match.
func (e *Error) Is(target error) bool {
	var t *Error
	return errors.As(target, &t) && t.Code == e.Code
}

// WithMessage returns a copy with a more specific message.
func (e *Error) WithMessage(m string) *Error {
	return &Error{Code: e.Code, Status: e.Status, Message: m}
}

// Unified error codes. Unknown and inaccessible objects are deliberately
// indistinguishable: both are ErrNotFound.
var (
	ErrUnauthorized        = &Error{"unauthorized", http.StatusUnauthorized, i18n.T("Přihlášení chybí nebo už neplatí.")}
	ErrForbidden           = &Error{"forbidden", http.StatusForbidden, i18n.T("K této operaci nemáte oprávnění.")}
	ErrNotFound            = &Error{"not_found", http.StatusNotFound, i18n.T("Záznam neexistuje nebo k němu nemáte přístup.")}
	ErrVersionConflict     = &Error{"version_conflict", http.StatusConflict, i18n.T("Záznam mezitím někdo změnil. Načtěte aktuální verzi.")}
	ErrIdempotencyConflict = &Error{"idempotency_conflict", http.StatusConflict, i18n.T("Pod tímto klíčem už existuje jiný požadavek.")}
	ErrStateConflict       = &Error{"state_conflict", http.StatusConflict, i18n.T("Operace v aktuálním stavu není možná.")}
	ErrApprovalInvalid     = &Error{"approval_invalid", http.StatusConflict, i18n.T("Schválení už neplatí, nasazení nezačne.")}
	ErrLeaseLost           = &Error{"lease_lost", http.StatusConflict, i18n.T("Pronájem úkolu už neplatí.")}
	ErrInvalid             = &Error{"invalid_request", http.StatusBadRequest, i18n.T("Požadavek není platný.")}
	ErrTooLarge            = &Error{"too_large", http.StatusRequestEntityTooLarge, i18n.T("Obsah je příliš velký.")}
	ErrRateLimited         = &Error{"rate_limited", http.StatusTooManyRequests, i18n.T("Příliš mnoho pokusů. Zkuste to později.")}
	ErrUnavailable         = &Error{"unavailable", http.StatusServiceUnavailable, i18n.T("Služba je dočasně nedostupná.")}
	ErrInternal            = &Error{"internal", http.StatusInternalServerError, i18n.T("Neočekávaná chyba.")}
)

// AsError maps any error to a public one; unknown errors become ErrInternal.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return ErrInternal
}
