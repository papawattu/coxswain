package dnsforwarder

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// EnvAllow is the environment variable that carries the AllowConfig as JSON from the
// operator to the forwarder.
const EnvAllow = "DNS_FORWARDER_ALLOW"

// AllowConfig is the list as the operator writes it.
type AllowConfig struct {
	// Names are the complete names that the forwarder answers. An empty list is valid
	// and refuses every name; a missing list is an error.
	Names []string `json:"names"`
	// Searches is the search list of the pods that use the forwarder.
	Searches []string `json:"searches,omitempty"`
}

// Decision is what the forwarder does with a name.
type Decision int

const (
	// Refuse answers REFUSED. It is the zero value: what is not known is refused.
	Refuse Decision = iota
	// Forward asks the cluster DNS for the name.
	Forward
	// SearchForm answers NXDOMAIN without asking the cluster DNS: a resolver makes the
	// name from the search list on its way to an allowed name. REFUSED would end that
	// lookup (glibc), so an allowed short name would fail.
	SearchForm
)

// AllowList decides for each name. A nil or zero AllowList refuses every name.
type AllowList struct {
	decisions map[string]Decision // the key is lower case, with the dot at the end
}

var nameLabel = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?$`)

// canonical is the form in which names are compared.
func canonical(name string) string {
	return strings.ToLower(strings.TrimSuffix(name, ".")) + "."
}

func validName(name string) error {
	name = strings.TrimSuffix(canonical(name), ".")
	if len(name) > 253 {
		return fmt.Errorf("name %q is too long", name)
	}
	for label := range strings.SplitSeq(name, ".") {
		if !nameLabel.MatchString(label) {
			return fmt.Errorf("%q is not a DNS name", name)
		}
	}
	return nil
}

// ParseAllowList reads an AllowConfig. With an error there is no list, and the caller
// must not answer any name.
func ParseAllowList(s string) (*AllowList, error) {
	var cfg AllowConfig
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("read the list of allowed names: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("read the list of allowed names: text after the list")
	}
	if cfg.Names == nil {
		return nil, errors.New(`the list of allowed names has no "names"`)
	}
	for _, names := range [][]string{cfg.Names, cfg.Searches} {
		for _, name := range names {
			if err := validName(name); err != nil {
				return nil, fmt.Errorf("the list of allowed names: %w", err)
			}
		}
	}
	a := &AllowList{decisions: map[string]Decision{}}
	for _, name := range cfg.Names {
		for _, form := range searchForms(canonical(name), cfg.Searches) {
			a.decisions[form] = SearchForm
		}
	}
	// After all forms: a name of the list can also be a form of another one.
	for _, name := range cfg.Names {
		a.decisions[canonical(name)] = Forward
	}
	return a, nil
}

// searchForms gives the names that a resolver can ask for before it finds name: name and
// each short form of it, alone and with each search domain.
func searchForms(name string, searches []string) []string {
	shorts := []string{name}
	for _, s := range searches {
		if short, ok := strings.CutSuffix(name, "."+canonical(s)); ok {
			shorts = append(shorts, short+".")
		}
	}
	forms := make([]string, 0, len(shorts)*(1+len(searches)))
	for _, short := range shorts {
		forms = append(forms, short)
		for _, s := range searches {
			forms = append(forms, short+canonical(s))
		}
	}
	return forms
}

// Decide returns the decision for a name. For a name that is not refused it also returns
// the name as the list has it, so that the letter case of the client goes no further.
func (a *AllowList) Decide(name string) (Decision, string) {
	if a == nil {
		return Refuse, name
	}
	c := canonical(name)
	if d := a.decisions[c]; d != Refuse {
		return d, c
	}
	return Refuse, name
}
