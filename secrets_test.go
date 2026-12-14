package main

import (
	"context"
	"math"
	"strings"
	"testing"
)

// The examples are built from parts, so that no scanner takes this source for a credential.
var (
	pemHead   = "-----BEGIN " + "RSA PRIVATE KEY-----"
	awsID     = "AK" + "IAIOSFODNN7EXAMPLE"
	awsTemp   = "AS" + "IAIOSFODNN7EXAMPLE"
	awsSecret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYQ7zV3nB5kL"
	ghToken   = "gh" + "p_" + "abcdefghijklmnopqrstuvwxyz0123456789"
	ghPAT     = "github" + "_pat_" + strings.Repeat("a1", 11) + "_" + strings.Repeat("Zy9", 19) + "k0"
	slackTok  = "xo" + "xb-123456789012-1234567890123-AbCdEfGhIjKlMnOpQrStUvWx"
	stripeKey = "sk" + "_live_" + "4eC39HqLyjWDarjtT1zdp7dc"
	googleKey = "AI" + "za" + strings.Repeat("aB3_-", 7)
	openAIKey = "sk" + "-" + strings.Repeat("aB3xY9", 8)
	claudeKey = "sk" + "-ant-api03-" + strings.Repeat("xY9_-", 10)
	jwtValue  = "eyJhbGciOiJIUzI1NiJ9" + "." + "eyJzdWIiOiIxMjM0NTY3ODkwIn0" + "." + "dBjftJeZ4CVPmB92K27uhbUJU1p1r"
	urlSecret = "s3cr3tPassw0rd"
	assignVal = "Xk9$mQ2vLp7Rz"
	hexVal    = "8f14e45fceea167a5a36dedd4bea2543"
	mixedVal  = "Zx81KqP0aLm9Tn42Ws"
)

// credCase is one pattern with texts that it must refuse and texts that must store.
type credCase struct {
	kind   string
	secret string // the part that the error must not show
	bad    []string
	ok     []string
}

func credCases() []credCase {
	return []credCase{
		{kind: "private key block", secret: "MIIEpAIBAAKCAQEA",
			bad: []string{pemHead + "\nMIIEpAIBAAKCAQEA\n-----END RSA PRIVATE KEY-----", "-----BEGIN " + "PRIVATE KEY-----", "-----BEGIN " + "OPENSSH PRIVATE KEY-----\nb3Blbn"},
			ok:  []string{"The PEM block starts with a BEGIN line for the private key.", "-----BEGIN " + "CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----", "-----BEGIN " + "PUBLIC KEY-----"}},
		{kind: "AWS access key id", secret: awsID,
			bad: []string{"deploy with " + awsID + " now", awsTemp, "id=" + awsID + "."},
			ok:  []string{"The AWS access key is in the vault.", "AKIA keys have 20 characters.", "akiaiosfodnn7example", awsID + "XTRA"}},
		{kind: "AWS secret access key", secret: awsSecret,
			bad: []string{"aws_secret_access_key = " + awsSecret, "AWS_SECRET_ACCESS_KEY=\"" + awsSecret + "\"", "aws_secret_access_key: " + awsSecret},
			ok:  []string{"aws_secret_access_key is read from the environment.", "aws_secret_access_key = ${AWS_SECRET}", "aws_secret_access_key = " + strings.Repeat("x", 40)}},
		{kind: "GitHub token", secret: ghToken,
			bad: []string{"use " + ghToken + " for CI", ghPAT},
			ok:  []string{"ghp_ tokens start with ghp_.", "ghp_short", "github_pat_ is the prefix of a fine-grained token."}},
		{kind: "Slack token", secret: slackTok,
			bad: []string{slackTok, "bot " + slackTok + " posts"},
			ok:  []string{"xoxb tokens are bot tokens.", "xox is not a token"}},
		{kind: "Stripe secret key", secret: stripeKey,
			bad: []string{stripeKey, "rk" + "_live_" + "4eC39HqLyjWDarjtT1zdp7dc"},
			ok:  []string{"sk_live_ keys must be rotated.", "sk" + "_test_" + "4eC39HqLyjWDarjtT1zdp7dc is a test key"}},
		{kind: "Google API key", secret: googleKey,
			bad: []string{googleKey, "key=" + googleKey},
			ok:  []string{"AIza keys are Google keys.", "AIzaShort"}},
		{kind: "OpenAI or Anthropic key", secret: openAIKey,
			bad: []string{openAIKey, claudeKey},
			ok:  []string{"sk-learn is an alias of scikit-learn.", "The sk-ant prefix marks an Anthropic key.", "a task-based sk-short plan", "sk-" + strings.Repeat("a", 20)}},
		{kind: "JSON web token", secret: jwtValue,
			bad: []string{"Authorization: Bearer " + jwtValue, jwtValue},
			ok:  []string{"A JSON header starts with eyJ after base64.", "version 1.2.3 of the api", "a.b.c", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIi"}},
		{kind: "password in a URL", secret: urlSecret,
			bad: []string{"post" + "gres://admin:" + urlSecret + "@db.internal:5432/app", "connect to https://bob:" + urlSecret + "@example.com/x"},
			ok: []string{"post" + "gres://admin@db.internal/app", "post" + "gres://admin:${DB_PASSWORD}@db.internal/app", "http://user:<password>@host/x",
				"https://example.com:8080/path", "mailto:me@example.com", "post" + "gres://admin:$DB_PASSWORD@db"}},
		{kind: "assigned credential", secret: assignVal,
			bad: []string{"password = \"" + assignVal + "\"", "API_KEY: " + hexVal, "client_secret=" + mixedVal, "db.passwd: '" + assignVal + "'", "apikey=" + hexVal},
			ok: []string{"password = ***", "token: <redacted>", "secret=${SECRET_VALUE}", "api_key: $API_KEY_VALUE", "token: xxxxxxxxxxxxxxxx",
				"the password is stored in the vault", "api_key: configured-in-the-vault", "tokenizer = bert-base-uncased-model",
				"password = changeme-please-1234", "secret: your-secret-here-1234", "token: short1", "password: aaaaaaaaaaaa1", "secret = {{ .Values.secret1234 }}"}},
	}
}

func TestCredentialPatterns(t *testing.T) {
	for _, c := range credCases() {
		for _, text := range c.bad {
			t.Run(c.kind+" refused", func(t *testing.T) {
				field, kind, found := findCredential(text)
				if !found || kind != c.kind || field != "text" {
					t.Errorf("findCredential(%q) = (%q, %q, %v), want kind %q in the text", text, field, kind, found, c.kind)
				}
			})
		}
		for _, text := range c.ok {
			t.Run(c.kind+" stored", func(t *testing.T) {
				if field, kind, found := findCredential(text); found {
					t.Errorf("findCredential(%q) = (%q, %q), want no match", text, field, kind)
				}
			})
		}
	}
}

func TestEntropy(t *testing.T) {
	cases := []struct {
		in   string
		want float64
	}{{"", 0}, {"aaaa", 0}, {"abab", 1}, {"abcd", 2}, {"abcdefgh", 3}}
	for _, c := range cases {
		if got := shannonBits(c.in); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("shannonBits(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	if credentialEntropy != 3.5 || credentialMinLen != 12 {
		t.Errorf("thresholds = %v bits, %d characters", credentialEntropy, credentialMinLen)
	}
}

func TestCredentialInEveryField(t *testing.T) {
	cases := []struct {
		name  string
		field string
		args  StoreArgs
	}{
		{"kind", "kind", StoreArgs{Text: "Prefer tabs", Kind: awsID}},
		{"a tag", "tag", StoreArgs{Text: "Prefer tabs", Tags: []string{"go", ghToken}}},
		{"source", "source", StoreArgs{Text: "Prefer tabs", Source: "https://u:" + urlSecret + "@example.com/x"}},
		{"text", "text", StoreArgs{Text: "use " + stripeKey}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			m := readyMemory(t, f)
			_, err := m.Store(context.Background(), c.args)
			if err == nil || !strings.Contains(err.Error(), "the "+c.field+" holds a credential") {
				t.Fatalf("err = %v, want a refusal that names the %s", err, c.field)
			}
			if len(f.adds) != 0 || len(f.docs) != 0 {
				t.Errorf("a refused store wrote %d requests, %d documents", len(f.adds), len(f.docs))
			}
		})
	}
}

func TestRefusalNeverEchoesTheSecret(t *testing.T) {
	for _, c := range credCases() {
		for _, text := range c.bad {
			f := newFake()
			m := readyMemory(t, f)
			_, err := m.Store(context.Background(), StoreArgs{Text: "note: " + text, Kind: "fact", Tags: []string{"ci"}, Source: "chat"})
			if err == nil {
				t.Fatalf("%s: %q was stored", c.kind, text)
			}
			msg := err.Error()
			if !strings.Contains(msg, c.kind) || !strings.Contains(msg, "Nothing was stored") {
				t.Errorf("message %q must name %q and say that nothing was stored", msg, c.kind)
			}
			secret := text
			if len(secret) > 40 {
				secret = c.secret
			}
			for i := 0; i+6 <= len(c.secret); i++ {
				if strings.Contains(msg, c.secret[i:i+6]) {
					t.Errorf("message %q shows %q of the secret", msg, c.secret[i:i+6])
				}
			}
			_ = secret
		}
	}
}

func TestRefusalMessage(t *testing.T) {
	_, err := readyMemory(t, newFake()).Store(context.Background(), StoreArgs{Text: "id " + awsID})
	const want = "memory_store refused: the text holds a credential (AWS access key id). Nothing was stored. Remove the value, or write that it exists without the value, and store again."
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}

func TestGuardCoversScopesFormatsAndReplace(t *testing.T) {
	for _, metadata := range []bool{false, true} {
		for _, scope := range []string{"project", "shared"} {
			t.Run(scope, func(t *testing.T) {
				h := newHarness(t, func(f *fakeAPI) { seedDoc(f, "mem_old", "an outdated fact about builds") })
				h.mem.WithMetadataMode(metadata)
				res, err := h.call(t, toolStore, map[string]any{"text": "token " + ghToken, "scope": scope})
				if err != nil || !res.IsError || !strings.Contains(resultText(t, res), "GitHub token") {
					t.Fatalf("err = %v, res = %+v", err, res)
				}
				if strings.Contains(resultText(t, res), ghToken[:8]+ghToken[8:16]) {
					t.Error("the result shows part of the token")
				}
				if len(h.fake.adds) != 0 {
					t.Errorf("writes = %d, want none", len(h.fake.adds))
				}
				if _, ok := h.fake.indexes[sharedIndexKey]; ok {
					t.Error("a refused shared store must not create the shared index")
				}
			})
		}
	}
	t.Run("a replace with a credential changes nothing", func(t *testing.T) {
		h := newHarness(t, func(f *fakeAPI) { seedDoc(f, "mem_old", "an outdated fact about builds") })
		res, _ := h.call(t, toolStore, map[string]any{"text": "now use " + awsID, "replaces": 0})
		if !res.IsError || len(h.fake.adds) != 0 || h.fake.docs[0].deleted || h.fake.docs[0].meta != nil {
			t.Errorf("res = %+v, adds = %d: the old memory must stay as it was", res, len(h.fake.adds))
		}
	})
	t.Run("text without a credential still stores", func(t *testing.T) {
		h := newHarness(t, nil)
		if got := toolText(t, h, toolStore, map[string]any{"text": "The AWS access key is in the vault."}); !strings.Contains(got, "Stored memory") {
			t.Errorf("reply = %q", got)
		}
	})
}

func TestReadsAreNotScanned(t *testing.T) {
	h := newHarness(t, func(f *fakeAPI) { seedScored(f, "mem_old", "old note with "+awsID, 0.9) })
	for tool, args := range map[string]map[string]any{
		toolGet:    {"id": 0},
		toolSearch: {"query": "old note"},
		toolRecall: {"query": "old note"},
	} {
		res, err := h.call(t, tool, args)
		if err != nil || res.IsError || !strings.Contains(resultText(t, res), awsID) {
			t.Errorf("%s: err = %v, res = %+v: a stored memory must still read", tool, err, res)
		}
	}
}
