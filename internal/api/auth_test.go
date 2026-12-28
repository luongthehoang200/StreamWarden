package api

import (
	"strings"
	"testing"
)

func TestParseTokensRefusesSharedToken(t *testing.T) {
	if _, err := ParseTokens("live:service:token-one,alice:moderator:token-two"); err != nil {
		t.Fatal(err)
	}
	_, err := ParseTokens("live:service:same-token,alice:moderator:same-token")
	if err == nil {
		t.Fatal("two callers with one token were accepted")
	}
	if strings.Contains(err.Error(), "same-token") {
		t.Errorf("the error leaks the token: %v", err)
	}
}
