package main

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
)

// Tokens of the tests. They are built from parts so that no scanner takes the source for a credential.
var (
	aliceToken      = "alice" + "-" + strings.Repeat("a1", 16)
	aliceOtherToken = "alice" + "-" + strings.Repeat("a2", 16)
	bobToken        = "bobby" + "-" + strings.Repeat("b1", 16)
	shortToken      = strings.Repeat("s", minTokenLen-1)
)

func hashOf(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func TestParseCredentials(t *testing.T) {
	a, b := hashOf(aliceToken), hashOf(bobToken)
	user := func(tenant, creds string) string {
		return fmt.Sprintf(`{"tenant":%q,"credentials":[%s]}`, tenant, creds)
	}
	cred := func(h string) string { return fmt.Sprintf(`{"token_sha256":%q}`, h) }
	file := func(users ...string) string { return `{"users":[` + strings.Join(users, ",") + `]}` }
	cases := []struct {
		name, raw, err string
	}{
		{"two users", file(user("alice", cred(a)), user("bob", cred(b))), ""},
		{"two tokens of one user", file(user("alice", cred(a)+","+cred(b))), ""},
		{"upper-case hash", file(user("alice", cred(strings.ToUpper(a)))), ""},
		{"empty file", "", "not valid JSON"},
		{"no user", file(), "names no user"},
		{"unknown field", `{"users":[],"admin":true}`, "not valid JSON"},
		{"a token field", file(`{"tenant":"alice","credentials":[{"token":"` + aliceToken + `"}]}`), "not valid JSON"},
		{"data after the object", file(user("alice", cred(a))) + "{}", "after the JSON object"},
		{"no tenant", file(user("", cred(a))), "users[0].tenant"},
		{"tenant is not a slug", file(user("Alice", cred(a))), "users[0].tenant"},
		{"one tenant twice", file(user("alice", cred(a)), user("alice", cred(b))), "users[1].tenant is the tenant of another user"},
		{"no credentials", file(user("alice", "")), "users[0] has no credentials"},
		{"one token for two users", file(user("alice", cred(a)), user("bob", cred(strings.ToUpper(a)))), "users[1].credentials[0].token_sha256 occurs more than once"},
		{"the token itself instead of its hash", file(user("alice", cred(aliceToken))), "must be the SHA-256"},
		{"short hash", file(user("alice", cred(a[:62]))), "must be the SHA-256"},
		{"no hash", file(user("alice", `{}`)), "must be the SHA-256"},
		{"index is not a slug", file(user("alice", `{"token_sha256":"`+a+`","index":"../x"}`)), "credentials[0].index"},
		{"index of the shared memory", file(user("alice", `{"token_sha256":"`+a+`","index":"graphann_shared_bob"}`)), "credentials[0].index"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, err := parseCredentials([]byte(c.raw))
			if c.err == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got := f.Users[0].Credentials[0].Index; got != defaultRemoteIndex {
					t.Errorf("index = %q, want the default", got)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("err = %v, want %q", err, c.err)
			}
			for _, secret := range []string{aliceToken, a, strings.ToUpper(a)} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("the error shows a value of the file: %v", err)
				}
			}
		})
	}
}

func TestKeyringLookup(t *testing.T) {
	alice, bob, short := &principal{}, &principal{}, &principal{}
	entry := func(token string, who *principal) keyringEntry {
		return keyringEntry{hash: sha256.Sum256([]byte(token)), who: who}
	}
	ring := keyring{entry(aliceToken, alice), entry(bobToken, bob), entry(shortToken, short)}
	cases := []struct {
		name, token string
		want        *principal
	}{
		{"first", aliceToken, alice},
		{"second", bobToken, bob},
		{"unknown", aliceOtherToken, nil},
		{"empty", "", nil},
		{"prefix", aliceToken[:len(aliceToken)-1], nil},
		{"longer", aliceToken + "x", nil},
		{"other case", strings.ToUpper(aliceToken), nil},
		{"the hash is not a token", hashOf(aliceToken), nil},
		{"a listed token that is too short", shortToken, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ring.lookup(c.token); got != c.want {
				t.Errorf("lookup = %p, want %p", got, c.want)
			}
		})
	}
	if (keyring{}).lookup(aliceToken) != nil {
		t.Error("an empty keyring accepted a token")
	}
}

func TestBearerToken(t *testing.T) {
	cases := []struct {
		name    string
		want    string
		headers []string
	}{
		{"bearer", "abc", []string{"Bearer abc"}},
		{"scheme in lower case", "abc", []string{"bearer abc"}},
		{"none", "", nil},
		{"empty", "", []string{""}},
		{"scheme only", "", []string{"Bearer "}},
		{"basic", "", []string{"Basic abc"}},
		{"no scheme", "", []string{"abc"}},
		{"two tokens", "", []string{"Bearer abc def"}},
		{"two headers", "", []string{"Bearer abc", "Bearer def"}},
		{"joined headers", "", []string{"Bearer abc,Bearer"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := bearerToken(c.headers)
			if got != c.want || ok != (c.want != "") {
				t.Errorf("got %q, %v", got, ok)
			}
		})
	}
}

func marshalKey(k any) ([]byte, error) { return x509.MarshalPKCS8PrivateKey(k) }
