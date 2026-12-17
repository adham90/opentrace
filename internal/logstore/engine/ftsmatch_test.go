package engine

import (
	"math/rand"
	"testing"

	"github.com/adham90/opentrace/internal/logstore/index"
)

// TestASCIIFullTextMatchAgreesWithTokenizer pins the allocation-free live-row
// matcher to the tokenizer the inverted index uses, so a row cannot match a
// query while live and stop matching once sealed (or the reverse).
func TestASCIIFullTextMatchAgreesWithTokenizer(t *testing.T) {
	reference := func(message string, tokens []string) bool {
		have := make(map[string]struct{})
		for _, tok := range index.Tokenize(message) {
			have[tok] = struct{}{}
		}
		for _, tok := range tokens {
			if _, ok := have[tok]; !ok {
				return false
			}
		}
		return len(tokens) > 0
	}
	alphabet := "aAbB-_ .,:/9x"
	rng := rand.New(rand.NewSource(3))
	word := func() string {
		b := make([]byte, 1+rng.Intn(4))
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b)
	}
	for range 20000 {
		message := ""
		for range rng.Intn(8) {
			message += word()
		}
		query := word() + " " + word()
		tokens := index.TokenizeUnique(query)
		if got, want := messageMatchesTokens(message, tokens), reference(message, tokens); got != want {
			t.Fatalf("message %q query %q: fast matcher %v, tokenizer %v", message, query, got, want)
		}
	}
}
