package common

import (
	"fmt"
	"strings"
)

// DefaultGroupKinds is the vocabulary of group kinds when GROUP_KINDS is not set: the levels of the DHBW's structure a source can name.
var DefaultGroupKinds = []string{"hochschule", "standort", "fakultaet", "studiendekanat", "studiengang", "kurs"}

// Kinds is the configured vocabulary of group kinds (GROUP_KINDS). A kind says what a group is ("kurs", "studiengang"), so consumers need not read it from the group's name. The empty kind means "none" and is always allowed.
type Kinds struct {
	allowed []string
}

// NewKinds builds the vocabulary from the configured names. Names follow the rules of relation names: they are compared and passed on as they are, so they must be token-safe and lowercase.
func NewKinds(names []string) (Kinds, error) {
	k := Kinds{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if !relationName.MatchString(n) {
			return Kinds{}, fmt.Errorf("invalid group kind %q: use lowercase letters, digits, '-' and '_', starting with a letter", n)
		}
		if !k.has(n) {
			k.allowed = append(k.allowed, n)
		}
	}
	return k, nil
}

func (k Kinds) has(name string) bool {
	for _, a := range k.allowed {
		if a == name {
			return true
		}
	}
	return false
}

// Check returns the normalized kind, or an error naming the allowed ones. Unknown kinds are refused rather than dropped: a misspelt "studiengnag" would otherwise reach every consumer as "no study programme" without anyone noticing.
func (k Kinds) Check(kind string) (string, error) {
	kind = NormalizeID(kind)
	if kind == "" || k.has(kind) {
		return kind, nil
	}
	allowed := "none configured"
	if len(k.allowed) > 0 {
		allowed = "allowed: " + strings.Join(k.allowed, ", ")
	}
	return "", fmt.Errorf("unknown group kind %q (%s)", kind, allowed)
}

// List returns the kinds in the configured order.
func (k Kinds) List() []string {
	return append([]string{}, k.allowed...)
}
