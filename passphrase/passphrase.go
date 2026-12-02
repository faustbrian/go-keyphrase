// Package passphrase generates and validates uniformly selected word-list
// passphrases with optional independently generated password affixes. Uniform
// selection assumes uniform independent source bytes. Parsing validates policy
// and representation, not that the supplied phrase was randomly generated.
package passphrase

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/big"
	"strings"
	"unicode/utf8"

	keyphrase "github.com/faustbrian/go-keyphrase/v2"
	"github.com/faustbrian/go-keyphrase/v2/password"
	"github.com/faustbrian/go-keyphrase/v2/wordlist"
)

const (
	maxWords      = 128
	maxListWords  = 1 << 15
	maxSeparator  = 64
	maxOutputSize = 131_199
)

// ErrorCode identifies a passphrase policy, parsing, or generation failure.
type ErrorCode string

const (
	// CodeInvalidPolicy reports malformed passphrase configuration.
	CodeInvalidPolicy ErrorCode = "invalid_policy"
	// CodeCollision reports a casing transform that collapses list entries.
	CodeCollision ErrorCode = "collision"
	// CodeAmbiguousSeparator reports a separator that prevents exact parsing.
	CodeAmbiguousSeparator ErrorCode = "ambiguous_separator"
	// CodeInsufficientEntropy reports an unmet entropy floor.
	CodeInsufficientEntropy ErrorCode = "insufficient_entropy"
	// CodeOversized reports a policy or input above resource limits.
	CodeOversized ErrorCode = "oversized"
	// CodeRandomness reports a failure while sampling words or affixes.
	CodeRandomness ErrorCode = "randomness"
	// CodeInvalidPhrase reports a phrase that does not satisfy its policy.
	CodeInvalidPhrase ErrorCode = "invalid_phrase"
	// CodeInvalidGenerator reports a nil generator dependency.
	CodeInvalidGenerator ErrorCode = "invalid_generator"
)

// Error omits phrase contents and generated secret material.
type Error struct {
	// Code identifies the category; package errors use the constants above.
	// Caller-supplied codes are rendered verbatim.
	Code ErrorCode
	// Cause retains the underlying error for errors.Is/As. Default formatting
	// omits its text; logging an extracted cause may disclose source data.
	Cause error
}

// Error formats only the operation and Code, never the wrapped Cause.
func (e *Error) Error() string {
	return fmt.Sprintf("passphrase: operation failed (%s)", e.Code)
}

// Unwrap returns Cause without sanitizing it for logging or encoding.
func (e *Error) Unwrap() error {
	return e.Cause
}

// Format prevents wrapped diagnostics from appearing in debug output.
func (e *Error) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, e.Error())
}

// MarshalText omits wrapped diagnostics from encoded output.
func (e *Error) MarshalText() ([]byte, error) {
	return []byte(e.Error()), nil
}

// Casing controls a deterministic display transform.
type Casing uint8

const (
	// Preserve keeps list words unchanged.
	Preserve Casing = iota
	// Lower applies Unicode lowercase mapping.
	Lower
	// Upper applies Unicode uppercase mapping.
	Upper
)

// Affix is an independently generated password separated from the word
// phrase by Separator.
type Affix struct {
	// Separator is nonempty valid UTF-8, at most 64 bytes; none of its code
	// points may occur in Policy.Alphabet.
	Separator string
	// Policy supplies a separately sampled Unicode password distribution. Do
	// not mutate its slices during a call.
	Policy password.Policy
}

// Policy defines a passphrase distribution.
type Policy struct {
	// WordList is a nonnil immutable list, with at most 32768 entries. It is
	// shared, not cloned.
	WordList *wordlist.List
	// Words is the number of independently selected words with replacement,
	// from 2 through 128; repeated words are permitted.
	Words int
	// Separator is nonempty valid UTF-8, at most 64 bytes, absent as a
	// substring of transformed list entries. Parsing uses it exactly.
	Separator string
	// Casing transforms each entry without changing selection count;
	// transformations that collapse entries are rejected.
	Casing Casing
	// Prefix optionally adds an independently sampled affix before the words;
	// the pointed configuration must not change during a call.
	Prefix *Affix
	// Suffix optionally adds an independently sampled affix after the words;
	// the pointed configuration must not change during a call.
	Suffix *Affix
	// MinimumEntropyBits is a finite nonnegative floor compared with
	// approximate Bits in Analyze, generation and Parse. It does not
	// authenticate a phrase's random origin.
	MinimumEntropyBits float64
}

// Distribution describes the exact number of possible outputs.
type Distribution struct {
	// Outcomes is an owned exact count: listSize^Words times the counts of
	// configured affixes. The caller may mutate it.
	Outcomes *big.Int
	// Bits estimates log2(Outcomes) from its leading at most 53 bits plus a
	// shift; it is not an exact logarithm or strength score.
	Bits float64
}

// Parsed contains caller-owned affix buffers and transformed list words.
type Parsed struct {
	// Prefix owns copied prefix bytes, or is nil if no prefix is configured;
	// clear it when no longer needed.
	Prefix keyphrase.Secret
	// Words owns its slice of exact transformed list strings. Strings and
	// copies cannot be wiped through the byte-buffer API.
	Words []string
	// Suffix owns copied suffix bytes, or is nil if no suffix is configured;
	// clear it when no longer needed.
	Suffix keyphrase.Secret
}

// Format prevents parsed phrase disclosure through formatting verbs.
func (Parsed) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "passphrase.Parsed{redacted}")
}

// LogValue prevents parsed phrase disclosure through log/slog.
func (Parsed) LogValue() slog.Value {
	return slog.StringValue("passphrase.Parsed{redacted}")
}

// MarshalText prevents parsed phrase disclosure through standard encoders.
func (Parsed) MarshalText() ([]byte, error) {
	return []byte("passphrase.Parsed{redacted}"), nil
}

// Generator generates passphrases from a shared selector. It adds no lock;
// concurrent use is safe only when the selector's source is concurrency-safe.
// Policy/affix slices and pointers must remain stable during each call.
type Generator struct {
	selector  *keyphrase.Selector
	passwords *password.Generator
}

type preparedPolicy struct {
	words        []string
	distribution Distribution
}

// NewGenerator creates a passphrase generator.
func NewGenerator(selector *keyphrase.Selector) (*Generator, error) {
	if selector == nil {
		return nil, &Error{Code: CodeInvalidGenerator}
	}
	passwordGenerator, _ := password.NewGenerator(selector)
	return &Generator{selector: selector, passwords: passwordGenerator}, nil
}

// DefaultGenerator returns a generator backed by crypto/rand.
func DefaultGenerator() *Generator {
	selector := keyphrase.DefaultSelector()
	passwordGenerator, _ := password.NewGenerator(selector)
	return &Generator{selector: selector, passwords: passwordGenerator}
}

// Analyze validates policy and returns its exact output count and approximate
// base-2 logarithm. Counts assume independent word/affix draws; they do not
// certify entropy from a caller-supplied randomness source.
func Analyze(policy Policy) (Distribution, error) {
	prepared, err := prepare(policy)
	if err != nil {
		return Distribution{}, err
	}

	return Distribution{
		Outcomes: new(big.Int).Set(prepared.distribution.Outcomes),
		Bits:     prepared.distribution.Bits,
	}, nil
}

// Generate returns a complete caller-owned UTF-8 buffer and never returns a
// partial phrase on failure. Source reads observe context; policy preparation
// and final assembly do not check it. No caller-owned policy storage is retained.
func (g *Generator) Generate(ctx context.Context, policy Policy) (keyphrase.Secret, error) {
	if g == nil || g.selector == nil || g.passwords == nil {
		return nil, &Error{Code: CodeInvalidGenerator}
	}
	prepared, err := prepare(policy)
	if err != nil {
		return nil, err
	}

	indices := make([]int, policy.Words)
	for index := range indices {
		selection, selectionErr := g.selector.Index(ctx, uint64(policy.WordList.Len())) // #nosec G115 -- prepare bounds the positive list length to 32,768.
		if selectionErr != nil {
			clear(indices)
			return nil, &Error{Code: CodeRandomness, Cause: selectionErr}
		}
		indices[index] = int(selection) // #nosec G115 -- selection is less than the list length bounded to 32,768.
	}

	prefix, err := g.generateAffix(ctx, policy.Prefix)
	if err != nil {
		clear(indices)
		return nil, err
	}
	suffix, err := g.generateAffix(ctx, policy.Suffix)
	if err != nil {
		clear(prefix)
		clear(indices)
		return nil, err
	}
	defer clear(prefix)
	defer clear(suffix)
	defer clear(indices)

	result := make(keyphrase.Secret, 0, estimatedSize(policy, prepared.words))
	if policy.Prefix != nil {
		result = append(result, prefix...)
		result = append(result, policy.Prefix.Separator...)
	}
	for index, wordIndex := range indices {
		if index > 0 {
			result = append(result, policy.Separator...)
		}
		result = append(result, prepared.words[wordIndex]...)
	}
	if policy.Suffix != nil {
		result = append(result, policy.Suffix.Separator...)
		result = append(result, suffix...)
	}

	return result, nil
}

// Parse validates and separates a phrase without treating entropy as a
// password-strength assertion. It copies affix bytes and the word slice, uses
// exact policy separators/transformed entries, and rejects invalid UTF-8 or input
// above 131199 bytes. It does not normalize or case-fold input words.
func Parse(encoded []byte, policy Policy) (Parsed, error) {
	prepared, err := prepare(policy)
	if err != nil {
		return Parsed{}, err
	}
	if len(encoded) > maxOutputSize {
		return Parsed{}, &Error{Code: CodeInvalidPhrase}
	}
	if !utf8.Valid(encoded) {
		return Parsed{}, &Error{Code: CodeInvalidPhrase}
	}

	remaining := encoded
	parsed := Parsed{}
	if policy.Prefix != nil {
		separator := []byte(policy.Prefix.Separator)
		position := bytes.Index(remaining, separator)
		if position == -1 || password.Validate(policy.Prefix.Policy, remaining[:position]) != nil {
			return Parsed{}, &Error{Code: CodeInvalidPhrase}
		}
		parsed.Prefix = append(keyphrase.Secret(nil), remaining[:position]...)
		remaining = remaining[position+len(separator):]
	}
	if policy.Suffix != nil {
		separator := []byte(policy.Suffix.Separator)
		position := bytes.LastIndex(remaining, separator)
		if position == -1 || password.Validate(policy.Suffix.Policy, remaining[position+len(separator):]) != nil {
			clear(parsed.Prefix)
			return Parsed{}, &Error{Code: CodeInvalidPhrase}
		}
		parsed.Suffix = append(keyphrase.Secret(nil), remaining[position+len(separator):]...)
		remaining = remaining[:position] //nolint:nilaway // LastIndex bounds position by len(remaining), and reslicing a nil slice within its length cannot panic.
	}

	parts := strings.Split(string(remaining), policy.Separator)
	if len(parts) != policy.Words {
		clear(parsed.Prefix)
		clear(parsed.Suffix)
		return Parsed{}, &Error{Code: CodeInvalidPhrase}
	}
	allowed := make(map[string]struct{}, len(prepared.words))
	for _, word := range prepared.words {
		allowed[word] = struct{}{}
	}
	for _, word := range parts {
		if _, exists := allowed[word]; !exists {
			clear(parsed.Prefix)
			clear(parsed.Suffix)
			return Parsed{}, &Error{Code: CodeInvalidPhrase}
		}
	}
	parsed.Words = append([]string(nil), parts...)

	return parsed, nil
}

func prepare(policy Policy) (*preparedPolicy, error) {
	if policy.WordList == nil || policy.Words < 2 || policy.Separator == "" ||
		len(policy.Separator) > maxSeparator || !utf8.ValidString(policy.Separator) ||
		policy.Casing > Upper || math.IsNaN(policy.MinimumEntropyBits) ||
		math.IsInf(policy.MinimumEntropyBits, 0) || policy.MinimumEntropyBits < 0 {
		return nil, &Error{Code: CodeInvalidPolicy}
	}
	if policy.Words > maxWords {
		return nil, &Error{Code: CodeOversized}
	}
	if policy.WordList.Len() > maxListWords {
		return nil, &Error{Code: CodeOversized}
	}

	words := policy.WordList.Words()
	transformed := make([]string, len(words))
	seen := make(map[string]struct{}, len(words))
	for index, word := range words {
		transformedWord := applyCasing(word, policy.Casing)
		if strings.Contains(transformedWord, policy.Separator) {
			return nil, &Error{Code: CodeAmbiguousSeparator}
		}
		if _, exists := seen[transformedWord]; exists {
			return nil, &Error{Code: CodeCollision}
		}
		seen[transformedWord] = struct{}{}
		transformed[index] = transformedWord
	}

	outcomes := new(big.Int).Exp(big.NewInt(int64(len(words))), big.NewInt(int64(policy.Words)), nil)
	for _, affix := range []*Affix{policy.Prefix, policy.Suffix} {
		if affix != nil {
			if affix.Separator == "" || len(affix.Separator) > maxSeparator ||
				!utf8.ValidString(affix.Separator) ||
				strings.ContainsAny(affix.Policy.Alphabet, affix.Separator) {
				return nil, &Error{Code: CodeAmbiguousSeparator}
			}
			affixDistribution, err := password.Analyze(affix.Policy)
			if err != nil {
				return nil, &Error{Code: CodeInvalidPolicy, Cause: err}
			}
			outcomes.Mul(outcomes, affixDistribution.Outcomes)
		}
	}

	bits := log2(outcomes)
	if policy.MinimumEntropyBits > bits {
		return nil, &Error{Code: CodeInsufficientEntropy}
	}
	if estimatedSize(policy, transformed) > maxOutputSize {
		return nil, &Error{Code: CodeOversized}
	}

	return &preparedPolicy{words: transformed, distribution: Distribution{Outcomes: outcomes, Bits: bits}}, nil
}

func (g *Generator) generateAffix(ctx context.Context, affix *Affix) (keyphrase.Secret, error) {
	if affix == nil {
		return nil, nil
	}
	secret, err := g.passwords.Generate(ctx, affix.Policy)
	if err != nil {
		return nil, &Error{Code: CodeRandomness, Cause: err}
	}
	return secret, nil
}

func applyCasing(word string, casing Casing) string {
	switch casing {
	case Lower:
		return strings.ToLower(word)
	case Upper:
		return strings.ToUpper(word)
	case Preserve:
		return word
	default:
		return word
	}
}

func estimatedSize(policy Policy, words []string) int {
	maximumWord := 0
	for _, word := range words {
		maximumWord = max(maximumWord, len(word))
	}
	size := policy.Words*maximumWord + (policy.Words-1)*len(policy.Separator)
	if policy.Prefix != nil {
		size = size + policy.Prefix.Policy.Length*utf8.UTFMax + len(policy.Prefix.Separator)
	}
	if policy.Suffix != nil {
		size = size + policy.Suffix.Policy.Length*utf8.UTFMax + len(policy.Suffix.Separator)
	}
	return size
}

// log2 uses a leading-bit projection to avoid overflowing float64 conversion
// for large exact counts. Dropped low bits and floating rounding mean this is
// an estimate, not an exact arbitrary-precision logarithm.
func log2(value *big.Int) float64 {
	bitLength := value.BitLen()
	shift := max(bitLength-53, 0)
	top := new(big.Int).Rsh(new(big.Int).Set(value), uint(shift))
	return float64(shift) + math.Log2(float64(top.Uint64()))
}
