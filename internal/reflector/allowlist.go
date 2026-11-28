package reflector

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// Allowlist restricts the controller to known sources and their approved target namespaces.
//
// With an allowlist the controller:
//   - handles only the listed sources; every other Secret, annotated or not, is ignored;
//   - creates copies exactly in the listed namespaces (source annotations are not used for targeting);
//   - never writes or deletes anything in a namespace that is not listed for that source.
//
// File format:
//
//	sources:
//	  - source: cert-manager/wildcard-therodev-tls
//	    targets: [3xui, argocd, netbird]
type Allowlist struct {
	Sources []AllowedSource `json:"sources"`
	index   map[string]map[string]bool
}

type AllowedSource struct {
	Source  string   `json:"source"`
	Targets []string `json:"targets"`
}

func LoadAllowlist(path string) (*Allowlist, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseAllowlist(b)
}

func ParseAllowlist(b []byte) (*Allowlist, error) {
	var a Allowlist
	if err := yaml.UnmarshalStrict(b, &a); err != nil {
		return nil, fmt.Errorf("allowlist: %w", err)
	}
	a.index = map[string]map[string]bool{}
	for _, s := range a.Sources {
		ns, name, ok := strings.Cut(s.Source, "/")
		if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf("allowlist: source %q must be <namespace>/<name>", s.Source)
		}
		if _, dup := a.index[s.Source]; dup {
			return nil, fmt.Errorf("allowlist: source %q listed twice", s.Source)
		}
		if len(s.Targets) == 0 {
			return nil, fmt.Errorf("allowlist: source %q has no targets", s.Source)
		}
		t := map[string]bool{}
		for _, n := range s.Targets {
			n = strings.TrimSpace(n)
			if n == "" || strings.ContainsAny(n, "/*,") {
				return nil, fmt.Errorf("allowlist: source %q: target %q must be a plain namespace name", s.Source, n)
			}
			if n == ns {
				return nil, fmt.Errorf("allowlist: source %q: target equals the source namespace", s.Source)
			}
			t[n] = true
		}
		a.index[s.Source] = t
	}
	if len(a.index) == 0 {
		return nil, fmt.Errorf("allowlist: no sources")
	}
	return &a, nil
}

// Has reports whether the source key is listed. A nil allowlist allows everything.
func (a *Allowlist) Has(source string) bool {
	if a == nil {
		return true
	}
	_, ok := a.index[source]
	return ok
}

// TargetAllowed reports whether the source may have a copy in ns. A nil allowlist allows everything.
func (a *Allowlist) TargetAllowed(source, ns string) bool {
	if a == nil {
		return true
	}
	return a.index[source][ns]
}

// Targets returns the listed target namespaces of a source.
func (a *Allowlist) Targets(source string) []string {
	var out []string
	for n := range a.index[source] {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Keys returns the listed source keys.
func (a *Allowlist) Keys() []string {
	var out []string
	for k := range a.index {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
