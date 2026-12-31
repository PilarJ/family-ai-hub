package domain

// Parts are the optional areas of the Hub the owner switches on. A part that is
// off is neither shown nor offered; its data stay. This is tidiness, not
// authorization: every existing check applies as before.
type Parts struct {
	Home    bool `json:"home"`
	Studio  bool `json:"studio"`
	Company bool `json:"company"`
	// MCP is the servers of others offered to AI clients; off until chosen.
	MCP bool `json:"mcp"`
}

// AllParts has everything on.
var AllParts = Parts{Home: true, Studio: true, Company: true, MCP: true}

// ToolOn tells whether the part a tool belongs to is on.
func (p Parts) ToolOn(tool string) bool { return tool != ToolHomeRead || p.Home }

// TaskTypeOn tells whether the part a task type belongs to is on.
func (p Parts) TaskTypeOn(name string) bool {
	switch name {
	case TaskHAPropose:
		return p.Home
	case TaskCodePropose:
		return p.Studio
	}
	return true
}
