package api

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Role says what a caller may do.
type Role string

const (
	Service   Role = "service"   // other backends: send events, read permissions, file appeals
	Moderator Role = "moderator" // people: review cases, decide appeals
	Admin     Role = "admin"     // operators: dead letters
)

type Principal struct {
	Name string
	Role Role
}

// Tokens maps the hash of a bearer token to its owner. Looking up a hash, not the
// token, leaves nothing useful for a timing attack to learn.
type Tokens map[[32]byte]Principal

// ParseTokens reads "name:role:token,name:role:token".
func ParseTokens(s string) (Tokens, error) {
	t := Tokens{}
	names := map[string]bool{}
	for entry := range strings.SplitSeq(s, ",") {
		parts := strings.SplitN(strings.TrimSpace(entry), ":", 3)
		// The entry may hold a secret, so errors must not quote it.
		if len(parts) != 3 || parts[0] == "" || len(parts[2]) < 8 {
			return nil, fmt.Errorf("token entry %d: want name:role:token with a token of 8+ characters", len(names)+1)
		}
		p := Principal{parts[0], Role(parts[1])}
		if !slices.Contains([]Role{Service, Moderator, Admin}, p.Role) {
			return nil, fmt.Errorf("token %s: unknown role %q", p.Name, p.Role)
		}
		// Names identify people in the audit log and in conflict-of-interest
		// checks. "machine" is who issues automatic strikes.
		if names[p.Name] || p.Name == "machine" {
			return nil, fmt.Errorf("token name %q is duplicated or reserved", p.Name)
		}
		names[p.Name] = true
		hash := sha256.Sum256([]byte(parts[2]))
		if other, ok := t[hash]; ok {
			return nil, fmt.Errorf("%s and %s have the same token", other.Name, p.Name)
		}
		t[hash] = p
	}
	return t, nil
}

type principalKey struct{}

func caller(r *http.Request) Principal {
	p, _ := r.Context().Value(principalKey{}).(Principal)
	return p
}

func (t Tokens) require(next http.Handler, roles ...Role) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		p, known := t[sha256.Sum256([]byte(token))]
		if !ok || !known {
			fail(w, http.StatusUnauthorized, "missing or unknown bearer token")
			return
		}
		if !slices.Contains(roles, p.Role) {
			fail(w, http.StatusForbidden, "role "+string(p.Role)+" may not do this")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}
