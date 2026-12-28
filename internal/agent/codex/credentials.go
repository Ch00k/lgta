package codex

import (
	"cmp"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"syscall"
	"time"
)

// maxAuthFile is far above the size of a login, which has three tokens of a few KiB.
const maxAuthFile = 1 << 20

// credentials are the content of Codex's auth.json, after a sign-in with ChatGPT.
type credentials struct {
	fields map[string]jsontext.Value
	tokens map[string]jsontext.Value // the content of the field "tokens"
}

// tokenNames are the tokens that Codex replaces when it renews a login.
var tokenNames = []string{"id_token", "access_token", "refresh_token"}

// owner is what a JWT of OpenAI says about whose it is.
type owner struct {
	account string
	user    string
}

func parseCredentials(content []byte) (*credentials, error) {
	var c credentials

	if err := json.Unmarshal(content, &c.fields); err != nil {
		return nil, errors.New("it is not in the expected format")
	}

	if err := json.Unmarshal(c.fields["tokens"], &c.tokens); err != nil || len(c.tokens) == 0 {
		return nil, errors.New("it has no ChatGPT login")
	}

	for _, name := range tokenNames {
		if c.token(name) == "" {
			return nil, fmt.Errorf("its %s is missing", name)
		}
	}

	if _, err := ownerOf(c.token("id_token")); err != nil {
		return nil, errors.New("its id_token is damaged")
	}

	if value, ok := c.fields["last_refresh"]; ok && json.Unmarshal(value, new(*time.Time)) != nil {
		return nil, errors.New("its last_refresh is not a time")
	}

	return &c, nil
}

// token returns a text in "tokens", or nothing when there is none.
func (c *credentials) token(name string) string {
	var text string
	if err := json.Unmarshal(c.tokens[name], &text); err != nil {
		return ""
	}

	return text
}

// ownerOf reads the owner from a JWT the way Codex does, without checking the signature. An error means that Codex cannot
// read the token either.
func ownerOf(token string) (owner, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return owner{}, errors.New("it is not a JWT")
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return owner{}, err
	}

	var claims struct {
		Auth struct {
			Account     string `json:"chatgpt_account_id"`
			ChatGPTUser string `json:"chatgpt_user_id"`
			User        string `json:"user_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return owner{}, err
	}

	return owner{account: claims.Auth.Account, user: cmp.Or(claims.Auth.ChatGPTUser, claims.Auth.User)}, nil
}

// sameOwner compares what the tokens say about their owner, besides the account that is named next to them. Somebody
// else's token with a changed owner has a wrong signature, so OpenAI refuses it. The refresh token names no owner.
func (c *credentials) sameOwner(other *credentials) bool {
	for _, name := range []string{"id_token", "access_token"} {
		// A token that cannot be read has no owner, which differs from one that has.
		mine, _ := ownerOf(c.token(name))
		others, _ := ownerOf(other.token(name))

		if mine != others {
			return false
		}
	}

	return c.token("account_id") == other.token("account_id")
}

func (c *credentials) secrets() []string {
	secrets := make([]string, len(tokenNames))
	for i, name := range tokenNames {
		secrets[i] = c.token(name)
	}

	return secrets
}

// renew returns the credentials with the tokens of a later version of the same login. Everything else stays, because it
// says where Codex sends the tokens, and how it signs in.
func (c *credentials) renew(content []byte) (*credentials, error) {
	later, err := parseCredentials(content)
	if err != nil {
		return nil, err
	}

	if !c.sameOwner(later) {
		return nil, errors.New("it is for another account")
	}

	renewed := &credentials{fields: maps.Clone(c.fields), tokens: maps.Clone(c.tokens)}

	for _, name := range tokenNames {
		renewed.tokens[name] = later.tokens[name]
	}

	if value, ok := later.fields["last_refresh"]; ok {
		renewed.fields["last_refresh"] = value
	}

	return renewed, nil
}

// document returns the content for auth.json. The same credentials always give the same.
func (c *credentials) document() []byte {
	fields := maps.Clone(c.fields)
	fields["tokens"] = marshal(c.tokens)

	return marshal(fields)
}

func marshal(fields map[string]jsontext.Value) jsontext.Value {
	content, err := json.Marshal(fields, json.Deterministic(true))
	if err != nil {
		panic(err) // every value was read from valid JSON
	}

	return content
}

// readUntrusted reads a small file that somebody else can have put there: not through a link, and without waiting for
// one that is no regular file.
func readUntrusted(path string) ([]byte, error) {
	//nolint:gosec // the callers choose the path
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, errors.New("it is a link")
	}

	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()

	switch {
	case err != nil:
		return nil, err
	case !info.Mode().IsRegular():
		return nil, errors.New("it is not a file")
	}

	content, err := io.ReadAll(io.LimitReader(file, maxAuthFile+1))
	if err == nil && len(content) > maxAuthFile {
		err = errors.New("it is too large")
	}

	return content, err
}
