package engine

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// accountFile is the on-disk format for exported accounts.
type accountFile struct {
	Format   string    `json:"format"`
	Version  int       `json:"version"`
	Accounts []Profile `json:"accounts"`
}

const accountFormat = "siptester-accounts"

// ExportProfiles serialises accounts for sharing or backup. Passwords are
// left out unless withPasswords is set (the file is plain text).
func ExportProfiles(profiles []Profile, withPasswords bool) ([]byte, error) {
	out := accountFile{Format: accountFormat, Version: 1}
	for _, p := range profiles {
		p.ID = ""
		if !withPasswords {
			p.Password = ""
		}
		out.Accounts = append(out.Accounts, p)
	}
	return json.MarshalIndent(out, "", "  ")
}

// ImportProfiles reads a file written by ExportProfiles (a bare JSON array
// of accounts or a single account object is accepted too). Every imported
// account gets a fresh ID; names already present in existing get a suffix.
func ImportProfiles(data []byte, existing []Profile) ([]Profile, error) {
	var list []Profile
	var f accountFile
	if err := json.Unmarshal(data, &f); err == nil && f.Accounts != nil {
		if f.Format != "" && f.Format != accountFormat {
			return nil, fmt.Errorf("not a SIP Tester accounts file (format %q)", f.Format)
		}
		list = f.Accounts
	} else if err := json.Unmarshal(data, &list); err != nil {
		var one Profile
		if err := json.Unmarshal(data, &one); err != nil {
			return nil, fmt.Errorf("not a SIP Tester accounts file: %w", err)
		}
		list = []Profile{one}
	}

	names := map[string]bool{}
	for _, p := range existing {
		names[p.Name] = true
	}
	var out []Profile
	for _, p := range list {
		p.Server = strings.TrimSpace(p.Server)
		if p.Server == "" {
			continue // not a usable account
		}
		p.ID = uuid.NewString()
		if p.Mode != ModeDirect {
			p.Mode = ModeRegister
		}
		if p.Name == "" {
			p.Name = p.Server
		}
		base := p.Name
		for n := 2; names[p.Name]; n++ {
			p.Name = fmt.Sprintf("%s (%d)", base, n)
		}
		names[p.Name] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the file contains no accounts")
	}
	return out, nil
}
