package main

import (
	"fmt"
	"math"
	"regexp"
	"strings"
)

const (
	// credentialEntropy is the least Shannon entropy, in bits for each character, of a value that
	// an assignment to a name such as password or token must have to count as a credential. A value
	// with a digit and fewer bits is a word or a placeholder, not a random key.
	credentialEntropy = 3.5
	// credentialMinLen is the least length of such a value.
	credentialMinLen = 12
)

// secretPattern is one kind of credential. valueGroup, when above 0, names the group that holds the
// value, which must not be a placeholder. needsEntropy applies the entropy rule to that value.
type secretPattern struct {
	re           *regexp.Regexp
	kind         string
	valueGroup   int
	needsEntropy bool
}

// secretPatterns are checked in order, so a specific kind wins over the general assignment.
var secretPatterns = []secretPattern{
	{kind: "private key block", re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
	{kind: "AWS access key id", re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{kind: "AWS secret access key", re: regexp.MustCompile(`(?i)aws_secret_access_key["']?\s*[:=]\s*["']?([A-Za-z0-9/+=]{40})`), valueGroup: 1},
	{kind: "GitHub token", re: regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36}\b|\bgithub_pat_[A-Za-z0-9]{22}_[A-Za-z0-9]{59}\b`)},
	{kind: "Slack token", re: regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`)},
	{kind: "Stripe secret key", re: regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{16,}`)},
	{kind: "Google API key", re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`)},
	{kind: "OpenAI or Anthropic key", re: regexp.MustCompile(`\bsk-(?:ant-)?[A-Za-z0-9_-]{32,}`)},
	{kind: "JSON web token", re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)},
	{kind: "password in a URL", re: regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s/:@]+:([^\s/@]+)@`), valueGroup: 1},
	{
		kind:       "assigned credential",
		re:         regexp.MustCompile(`(?i)\b[\w.-]*(?:password|passwd|secret|token|api[_-]?key|apikey)[\w.-]*["']?\s*[:=]\s*["']?([^\s"'<>,;]{12,})`),
		valueGroup: 1, needsEntropy: true,
	},
}

// placeholderRe matches a value that stands for a secret and is not one: a variable, a template,
// a mask, or a run of one character.
var placeholderRe = regexp.MustCompile(`^(?:\$|\{\{|%|<|\*+$|x+$|\.+$|#+$|-+$)`)

// placeholderWords mark a value that an author wrote as an example.
var placeholderWords = []string{"redacted", "changeme", "example", "placeholder", "your", "dummy", "sample", "replace"}

// isPlaceholder reports whether v looks like a stand-in for a secret.
func isPlaceholder(v string) bool {
	if placeholderRe.MatchString(v) {
		return true
	}
	low := strings.ToLower(v)
	for _, w := range placeholderWords {
		if strings.Contains(low, w) {
			return true
		}
	}
	return strings.Trim(low, "x*") == ""
}

// shannonBits returns the Shannon entropy of s in bits for each character.
func shannonBits(s string) float64 {
	if s == "" {
		return 0
	}
	counts := map[rune]int{}
	n := 0
	for _, r := range s {
		counts[r]++
		n++
	}
	var h float64
	for _, c := range counts {
		p := float64(c) / float64(n)
		h -= p * math.Log2(p)
	}
	return h
}

// looksLikeSecret applies the placeholder rule and, for an assignment, the entropy rule.
func (p secretPattern) looksLikeSecret(value string) bool {
	if isPlaceholder(value) {
		return false
	}
	if !p.needsEntropy {
		return true
	}
	return len(value) >= credentialMinLen && strings.ContainsAny(value, "0123456789") && shannonBits(value) >= credentialEntropy
}

// scanCredential returns the kind of the first credential in s. It never returns the matched text.
func scanCredential(s string) (kind string, found bool) {
	for _, p := range secretPatterns {
		for _, m := range p.re.FindAllStringSubmatch(s, -1) {
			if p.valueGroup == 0 || p.looksLikeSecret(m[p.valueGroup]) {
				return p.kind, true
			}
		}
	}
	return "", false
}

// findCredential checks one text. The field is "text".
func findCredential(text string) (field, kind string, found bool) {
	if k, ok := scanCredential(text); ok {
		return "text", k, true
	}
	return "", "", false
}

// credentialIn checks the text, kind, tags and source of a store.
func credentialIn(args StoreArgs) (field, kind string, found bool) {
	if f, k, ok := findCredential(args.Text); ok {
		return f, k, true
	}
	fields := []struct{ name, value string }{{"kind", args.Kind}, {"source", args.Source}}
	for _, t := range args.Tags {
		fields = append(fields, struct{ name, value string }{"tag", t})
	}
	for _, f := range fields {
		if k, ok := scanCredential(f.value); ok {
			return f.name, k, true
		}
	}
	return "", "", false
}

// credentialError is the error of a store that holds a credential. It names the kind and the
// field, and never the matched text.
type credentialError struct{ field, kind string }

func (e credentialError) Error() string {
	return fmt.Sprintf("memory_store refused: the %s holds a credential (%s). Nothing was stored. Remove the value, or write that it exists without the value, and store again.", e.field, e.kind)
}

func credentialRefusal(field, kind string) error { return credentialError{field: field, kind: kind} }
