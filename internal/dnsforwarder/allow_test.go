package dnsforwarder

import (
	"strings"
	"testing"
)

const testList = `{"names":["l-proxy.ns.svc.cluster.local","gitea.samples.svc.cluster.local"],` +
	`"searches":["ns.svc.cluster.local","svc.cluster.local","cluster.local"]}`

func mustParse(t *testing.T, s string) *AllowList {
	t.Helper()
	a, err := ParseAllowList(s)
	if err != nil {
		t.Fatalf("ParseAllowList(%s): %v", s, err)
	}
	return a
}

func TestDecide(t *testing.T) {
	a := mustParse(t, testList)
	for name, want := range map[string]Decision{
		"l-proxy.ns.svc.cluster.local.": Forward,
		"l-proxy.ns.svc.cluster.local":  Forward,
		"L-Proxy.NS.svc.Cluster.LOCAL.": Forward,

		"data.l-proxy.ns.svc.cluster.local.":    Refuse,
		"xl-proxy.ns.svc.cluster.local.":        Refuse,
		"ns.svc.cluster.local.":                 Refuse,
		"cluster.local.":                        Refuse,
		".":                                     Refuse,
		"":                                      Refuse,
		"github.com.":                           Refuse,
		"kubernetes.default.svc.cluster.local.": Refuse,
		// A form of the search list, but of a name that is not in the list.
		"github.com.ns.svc.cluster.local.": Refuse,
		"data.l-proxy.ns.svc.":             Refuse,
		"data.l-proxy.":                    Refuse,

		"l-proxy.":                             SearchForm,
		"l-proxy.svc.cluster.local.":           SearchForm,
		"l-proxy.cluster.local.":               SearchForm,
		"l-proxy.ns.":                          SearchForm,
		"l-proxy.ns.ns.svc.cluster.local.":     SearchForm,
		"l-proxy.ns.svc.":                      SearchForm,
		"L-PROXY.ns.svc.":                      SearchForm,
		"l-proxy.ns.svc.ns.svc.cluster.local.": SearchForm,
		"l-proxy.ns.svc.svc.cluster.local.":    SearchForm,
		"gitea.samples.svc.":                   SearchForm,
		"gitea.samples.svc.svc.cluster.local.": SearchForm,
		// The resolver tries the search list also after a complete name fails.
		"l-proxy.ns.svc.cluster.local.cluster.local.": SearchForm,
		// The search list of this namespace does not make "gitea" from the name.
		"gitea.": Refuse,
	} {
		if got, _ := a.Decide(name); got != want {
			t.Errorf("Decide(%q) = %d, want %d", name, got, want)
		}
	}
}

// The name that goes on is the one of the list, not the one of the client.
func TestDecideGivesTheNameOfTheList(t *testing.T) {
	if _, name := mustParse(t, testList).Decide("L-Proxy.NS.svc.Cluster.LOCAL"); name != "l-proxy.ns.svc.cluster.local." {
		t.Fatalf("name = %q", name)
	}
}

func TestDecideWithAnotherClusterDomain(t *testing.T) {
	a := mustParse(t, `{"names":["p.ns.svc.corp.example"],"searches":["ns.svc.corp.example","svc.corp.example","corp.example"]}`)
	for name, want := range map[string]Decision{
		"p.ns.svc.corp.example.": Forward, "p.ns.svc.": SearchForm, "p.ns.svc.cluster.local.": Refuse,
	} {
		if got, _ := a.Decide(name); got != want {
			t.Errorf("Decide(%q) = %d, want %d", name, got, want)
		}
	}
}

// Without a list no name is answered. A list without names is a list.
func TestNoListRefusesEveryName(t *testing.T) {
	var none *AllowList
	for _, a := range []*AllowList{none, {}, mustParse(t, `{"names":[]}`)} {
		for _, name := range []string{"l-proxy.ns.svc.cluster.local.", "github.com.", "."} {
			if got, _ := a.Decide(name); got != Refuse {
				t.Errorf("Decide(%q) without a list = %d, want Refuse", name, got)
			}
		}
	}
}

func TestParseAllowListFails(t *testing.T) {
	for what, s := range map[string]string{
		"empty": "", "not JSON": "l-proxy.ns.svc", "cut": testList[:40], "no names key": `{}`, "null": "null",
		"unknown key":   `{"names":["a.b"],"all":true}`,
		"the root":      `{"names":["."]}`,
		"an empty name": `{"names":[""]}`,
		"a wildcard":    `{"names":["*.cluster.local"]}`,
		"too long":      `{"names":["` + strings.Repeat("a", 64) + `.b"]}`,
		"bad search":    `{"names":["a.b"],"searches":[""]}`,
		"text after":    `{"names":["a.b"]} {"names":["c.d"]}`,
	} {
		if a, err := ParseAllowList(s); err == nil || a != nil {
			t.Errorf("%s: ParseAllowList = %v, %v; want no list and an error", what, a, err)
		}
	}
}
