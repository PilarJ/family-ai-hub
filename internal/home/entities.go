// Package home reads an allowlisted set of Home Assistant entities: the service
// used by the Hub, the adapter that alone holds the HA token, and a simulator.
package home

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"

	"familyhub/internal/i18n"
	"familyhub/internal/safefile"
)

// Duration is written as "15m" in JSON.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(raw []byte) error {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil || v < 0 {
		return fmt.Errorf(i18n.T("neplatná doba %q"), s)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// Entity maps a public alias to one Home Assistant entity.
type Entity struct {
	Alias        string   `json:"alias"`
	EntityID     string   `json:"entity_id"`
	Label        string   `json:"label"`
	Unit         string   `json:"unit,omitempty"` // overrides the unit from HA
	VoiceAllowed bool     `json:"voice_allowed,omitempty"`
	StaleAfter   Duration `json:"stale_after,omitempty"` // 0 = age does not matter
	// Attribute, when the owner names one, is returned next to the value: the
	// list of a forecast or of hourly prices. No other attribute ever is.
	Attribute string `json:"attribute,omitempty"`
}

var (
	aliasPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	entityIDPattern = regexp.MustCompile(`^[a-z0-9_]+\.[a-z0-9_]+$`)
	attributeName   = regexp.MustCompile(`^[A-Za-z0-9_]{0,64}$`)
)

// maxSeriesBytes limits one attribute; two days of quarter hours fit easily.
const maxSeriesBytes = 64 << 10

// LoadEntities reads a JSON array of entities.
func LoadEntities(path string) ([]Entity, error) {
	f, err := safefile.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 1<<20))
	dec.DisallowUnknownFields()
	var list []Entity
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf(i18n.T("seznam entit: %w"), err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New(i18n.T("seznam entit: text za koncem pole"))
	}
	if err := CheckEntities(list); err != nil {
		return nil, err
	}
	return list, nil
}

// CheckEntities verifies aliases, entity ids and labels.
func CheckEntities(list []Entity) error {
	seen := map[string]bool{}
	for _, e := range list {
		if !aliasPattern.MatchString(e.Alias) || !entityIDPattern.MatchString(e.EntityID) || e.Label == "" || !attributeName.MatchString(e.Attribute) || seen[e.Alias] {
			return fmt.Errorf(i18n.T("seznam entit: neplatná nebo opakovaná položka %q"), e.Alias)
		}
		seen[e.Alias] = true
	}
	return nil
}

// source is the fingerprint of the entity behind an alias.
func (e Entity) source() string {
	id := e.EntityID
	if e.Attribute != "" {
		id += "\n" + e.Attribute
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:8])
}

// reading is what the adapter returns: a value and when HA measured it.
type reading struct {
	Alias string `json:"alias"`
	// Source says what was read without naming it, so that a caller with another
	// mapping of the alias does not take the value for its own.
	Source     string    `json:"source"`
	Value      string    `json:"value"`
	Unit       string    `json:"unit,omitempty"`
	MeasuredAt time.Time `json:"measured_at"`
	// Series is the raw JSON of Entity.Attribute.
	Series json.RawMessage `json:"series,omitempty"`
}
