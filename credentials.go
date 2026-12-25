package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// minTokenLen is the least length of a bearer token. The credentials file holds only hashes, so the
	// server applies the rule to the token that a client presents: a short one never works.
	minTokenLen = 32
	// defaultRemoteIndex is the index of a credential that names none.
	defaultRemoteIndex = "default"
)

// credentialsFile is the JSON file of the HTTP mode. It is the only source of tenants and indexes.
type credentialsFile struct {
	Users []remoteUser `json:"users"`
}

// remoteUser is one tenant and the bearer tokens that open it.
type remoteUser struct {
	Tenant string `json:"tenant"`
	// APIKeyFile is the path of a file with the GraphANN key of this tenant. It is optional.
	APIKeyFile  string             `json:"graphann_api_key_file"`
	Credentials []remoteCredential `json:"credentials"`
}

// remoteCredential is the SHA-256 of one bearer token, and the index it opens.
type remoteCredential struct {
	TokenSHA256 string `json:"token_sha256"`
	Index       string `json:"index"`
}

// parseCredentials reads and checks the credentials file. An error names a value by its position and
// never shows it, because an operator can put a token where the hash belongs.
func parseCredentials(raw []byte) (credentialsFile, error) {
	var f credentialsFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return credentialsFile{}, errors.New("the credentials file is not valid JSON of the documented form")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return credentialsFile{}, errors.New("the credentials file holds data after the JSON object")
	}
	if len(f.Users) == 0 {
		return credentialsFile{}, errors.New("the credentials file names no user")
	}
	tenants := map[string]bool{}
	hashes := map[[sha256.Size]byte]bool{}
	for i := range f.Users {
		u := &f.Users[i]
		// A name that slugify changes could meet the name of another user on the server.
		if u.Tenant == "" || u.Tenant != slugify(u.Tenant) {
			return credentialsFile{}, fmt.Errorf("users[%d].tenant must use lower-case letters, digits and single hyphens, and at most 64 characters", i)
		}
		if tenants[u.Tenant] {
			return credentialsFile{}, fmt.Errorf("users[%d].tenant is the tenant of another user: put all credentials of a tenant in one entry", i)
		}
		tenants[u.Tenant] = true
		if len(u.Credentials) == 0 {
			return credentialsFile{}, fmt.Errorf("users[%d] has no credentials", i)
		}
		for j := range u.Credentials {
			c := &u.Credentials[j]
			h, err := decodeTokenHash(c.TokenSHA256)
			if err != nil {
				return credentialsFile{}, fmt.Errorf("users[%d].credentials[%d].token_sha256 %w", i, j, err)
			}
			if hashes[h] {
				return credentialsFile{}, fmt.Errorf("users[%d].credentials[%d].token_sha256 occurs more than once", i, j)
			}
			hashes[h] = true
			if c.Index == "" {
				c.Index = defaultRemoteIndex
			}
			// A slug holds no underscore, so this also keeps out the name of the shared memory.
			if c.Index != slugify(c.Index) {
				return credentialsFile{}, fmt.Errorf("users[%d].credentials[%d].index must use lower-case letters, digits and single hyphens, and at most 64 characters", i, j)
			}
		}
	}
	return f, nil
}

func decodeTokenHash(s string) (h [sha256.Size]byte, err error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != sha256.Size {
		return h, fmt.Errorf("must be the SHA-256 of the token as %d hex characters", hex.EncodedLen(sha256.Size))
	}
	copy(h[:], b)
	return h, nil
}

// keyring maps the hash of a token to its principal.
type keyring []keyringEntry

type keyringEntry struct {
	who  *principal
	hash [sha256.Size]byte
}

// lookup returns the principal of a token, or nil. It hashes the token and compares it with every
// entry in constant time, so the duration tells nothing about a stored hash or its position.
func (k keyring) lookup(token string) *principal {
	sum := sha256.Sum256([]byte(token))
	found := -1
	for i := range k {
		found = subtle.ConstantTimeSelect(subtle.ConstantTimeCompare(sum[:], k[i].hash[:]), i, found)
	}
	if found < 0 || len(token) < minTokenLen {
		return nil
	}
	return k[found].who
}

// bearerToken returns the token of an Authorization header list. It accepts exactly one header of the
// form "Bearer <token>", so two different credentials in one request are never a choice.
func bearerToken(headers []string) (string, bool) {
	if len(headers) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(scheme, "bearer") || token == "" || strings.ContainsAny(token, " \t,") {
		return "", false
	}
	return token, true
}
