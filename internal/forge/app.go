package forge

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/reason"
)

// installationToken lets the App act on the repo for an hour.
type installationToken struct {
	value   string
	expires time.Time
	// key is the content of the key file that the token was created with.
	key []byte
}

// signIn returns a token for the repo. It creates one if the last one is about to expire or the App's key was replaced.
func (g *GitHub) signIn(ctx context.Context) (string, error) {
	select {
	case g.signingIn <- struct{}{}:
		defer func() { <-g.signingIn }()
	case <-ctx.Done():
		return "", unavailable(ctx.Err())
	}
	key, err := os.ReadFile(g.config.KeyFile)
	if err != nil {
		return "", reason.Wrap("the GitHub App's key can't be read", err)
	}
	if g.token.value != "" && time.Until(g.token.expires) > 10*time.Minute && bytes.Equal(g.token.key, key) {
		return g.token.value, nil
	}

	app, err := appToken(g.config.AppID, key, time.Now())
	if err != nil {
		return "", reason.Wrap("the GitHub App's key can't be used", err)
	}
	var installation struct{ ID int64 }
	if err := g.send(ctx, http.MethodGet, "/repos/"+g.config.Repo+"/installation", app, nil, &installation); err != nil {
		return "", err
	}
	// The App may be installed on more repos, but this server needs only one.
	_, name, _ := strings.Cut(g.config.Repo, "/")
	var created struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", installation.ID)
	body := map[string][]string{"repositories": {name}}
	if err := g.send(ctx, http.MethodPost, path, app, body, &created); err != nil {
		return "", err
	}
	if created.Token == "" {
		return "", reason.New("GitHub sent no installation token")
	}
	g.token = installationToken{created.Token, created.ExpiresAt, key}
	return created.Token, nil
}

// signOut forgets a token that GitHub refused, unless it was replaced already.
func (g *GitHub) signOut(ctx context.Context, token string) {
	select {
	case g.signingIn <- struct{}{}:
		if g.token.value == token {
			g.token = installationToken{}
		}
		<-g.signingIn
	case <-ctx.Done():
	}
}

// appToken returns the JSON web token with which the App itself signs in.
func appToken(appID string, pemKey []byte, now time.Time) (string, error) {
	key, err := parseKey(pemKey)
	if err != nil {
		return "", err
	}
	// GitHub refuses a token that lasts more than 10 minutes or, if the clocks differ, seems to come from the future.
	claims, err := json.Marshal(map[string]any{"iss": appID, "iat": now.Unix() - 60, "exp": now.Unix() + 8*60})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + encode(signature), nil
}

// parseKey reads a key as GitHub creates it, or converted to PKCS #8. Its errors never contain the key.
func parseKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("not a private key in PEM format")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("not an RSA private key")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an RSA private key")
	}
	return key, nil
}
