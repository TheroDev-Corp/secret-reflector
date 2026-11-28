package reflector

import (
	"regexp"
	"strings"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Annotations are the ones used by emberstack/kubernetes-reflector, so sources and copies
// stay readable by both controllers.
const (
	Prefix         = "reflector.v1.k8s.emberstack.com/"
	AnnAllowed     = Prefix + "reflection-allowed"
	AnnAllowedNS   = Prefix + "reflection-allowed-namespaces"
	AnnAutoEnabled = Prefix + "reflection-auto-enabled"
	AnnAutoNS      = Prefix + "reflection-auto-namespaces"
	AnnReflects    = Prefix + "reflects"
	AnnAuto        = Prefix + "auto-reflects"
	AnnVersion     = Prefix + "reflected-version"
)

func truthy(s string) bool { return strings.EqualFold(strings.TrimSpace(s), "true") }

// IsSource reports whether the object asks for automatic reflection.
func IsSource(m metav1.Object) bool {
	a := m.GetAnnotations()
	return truthy(a[AnnAllowed]) && truthy(a[AnnAutoEnabled])
}

// IsAutoCopyOf reports whether m is an automatic copy of the source "<ns>/<name>".
func IsAutoCopyOf(m metav1.Object, sourceKey string) bool {
	a := m.GetAnnotations()
	return a[AnnReflects] == sourceKey && truthy(a[AnnAuto])
}

var reCache sync.Map // pattern -> *regexp.Regexp (nil for invalid)

func compile(p string) *regexp.Regexp {
	if v, ok := reCache.Load(p); ok {
		re, _ := v.(*regexp.Regexp)
		return re
	}
	re, err := regexp.Compile("^(?:" + p + ")$")
	if err != nil {
		re = nil
	}
	reCache.Store(p, re)
	return re
}

// MatchList implements Emberstack's list syntax: comma-separated namespace names or
// regular expressions, each matched against the whole namespace name.
func MatchList(list, ns string) bool {
	for _, p := range strings.Split(list, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if p == ns {
			return true
		}
		if re := compile(p); re != nil && re.MatchString(ns) {
			return true
		}
	}
	return false
}

// Wants reports whether a source with these annotations wants an automatic copy in ns.
// An empty allowed list means "allowed everywhere", as in Emberstack.
func Wants(sourceAnnotations map[string]string, sourceNS, ns string) bool {
	if ns == sourceNS {
		return false
	}
	allowed, auto := sourceAnnotations[AnnAllowedNS], sourceAnnotations[AnnAutoNS]
	if auto == "" {
		return false
	}
	return (allowed == "" || MatchList(allowed, ns)) && MatchList(auto, ns)
}
