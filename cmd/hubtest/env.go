package main

import (
	"encoding/json"
	"fmt"
	"os"
)

// Account is a test identity created by the shell scripts.
type Account struct {
	Name     string `json:"name"`
	Password string `json:"password"`
	PAT      string `json:"pat"`
}

// Env describes a running installation. The file holds secrets and lives only
// in the temporary directory of a test run.
type Env struct {
	BaseURL  string             `json:"base_url"`
	Accounts map[string]Account `json:"accounts"` // by role: adam, eva, kid, voice
	Nodes    map[string]string  `json:"nodes"`    // node tokens by purpose
}

func loadEnv(path string) (*Env, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var e Env
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, fmt.Errorf("environment file: %w", err)
	}
	return &e, nil
}

// pat returns a client authenticated with the account's personal token.
func (e *Env) client(role string) (*api, error) {
	a, ok := e.Accounts[role]
	if !ok || a.PAT == "" {
		return nil, skipf("test account %q with a token is missing", role)
	}
	return &api{base: e.BaseURL, token: a.PAT}, nil
}

var readFile = os.ReadFile

func writeJSONFile(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}
