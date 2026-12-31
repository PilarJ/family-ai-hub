package settings

import "encoding/json"

// The panel gate is switched in the same record as the parts, under "panel".
// Like the part "mcp": anything but a clear yes is off.

// panelChoice is what the record says of the gate; nil if it was never chosen.
func panelChoice(raw []byte) *bool {
	var r struct {
		Panel *bool `json:"panel"`
	}
	if len(raw) > maxHostBytes || json.Unmarshal(raw, &r) != nil {
		return nil
	}
	return r.Panel
}

// PanelOnData reads the choice from the record's content.
func PanelOnData(raw []byte) bool {
	on := panelChoice(raw)
	return on != nil && *on
}

// WithPanel returns the record with the panel gate set and the rest as it was.
func WithPanel(raw []byte, on bool) []byte {
	record := map[string]any{}
	if json.Unmarshal(raw, &record) != nil || record == nil {
		record = map[string]any{}
	}
	record["panel"] = on
	out, _ := json.MarshalIndent(record, "", "  ") // of what was just parsed
	return append(out, '\n')
}

// PanelOn reads the owner's choice of the panel gate.
func (d Dir) PanelOn() bool {
	raw, err := d.hostFile(PartsFile)
	return err == nil && PanelOnData(raw)
}

// PanelChosen tells whether the gate was ever switched: one that is off since
// may still hold its port.
func (d Dir) PanelChosen() bool {
	raw, err := d.hostFile(PartsFile)
	return err == nil && panelChoice(raw) != nil
}

// SavePanel switches the panel gate; the choice of the parts stays.
func (d Dir) SavePanel(on bool) error {
	raw, err := d.hostFile(PartsFile)
	if err != nil {
		return err
	}
	return d.write(PartsFile, WithPanel(raw, on))
}
