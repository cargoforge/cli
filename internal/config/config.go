// Package config stores the CLI's sign-in: the API's address and the token
// `cargoforge login` collected. It lives in the user's config directory
// (~/.config/cargoforge/credentials.json on Linux), readable by them only.
//
// CARGOFORGE_TOKEN (an API key, e.g. in CI) and CARGOFORGE_API_URL override
// what's stored, without changing it.
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// DefaultAPIURL is CargoForge's public API.
const DefaultAPIURL = "https://api.cargoforge.dev"

// Credentials is what `cargoforge login` stores.
type Credentials struct {
	APIURL    string     `json:"api_url"`
	Token     string     `json:"token"`
	TokenID   string     `json:"token_id,omitempty"`
	Email     string     `json:"email,omitempty"`
	Scope     string     `json:"scope,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Dir is where the CLI keeps its files; CARGOFORGE_CONFIG_DIR overrides it.
func Dir() (string, error) {
	if dir := os.Getenv("CARGOFORGE_CONFIG_DIR"); dir != "" {
		return dir, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "cargoforge"), nil
}

func path() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "credentials.json"), nil
}

// Load returns the stored sign-in, or an empty one if there's none.
func Load() (Credentials, error) {
	var creds Credentials
	p, err := path()
	if err != nil {
		return creds, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return creds, nil
	}
	if err != nil {
		return creds, err
	}
	if err := json.Unmarshal(data, &creds); err != nil {
		return creds, errors.New("the stored sign-in is unreadable; run `cargoforge login` again")
	}
	return creds, nil
}

// Save stores the sign-in, readable by the current user only.
func Save(creds Credentials) error {
	p, err := path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Clear removes the stored sign-in.
func Clear() error {
	p, err := path()
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Resolve is the API address and token to use: the environment first, then
// what's stored. token is "" when signed out.
func Resolve() (apiURL, token string, err error) {
	creds, err := Load()
	if err != nil && os.Getenv("CARGOFORGE_TOKEN") == "" {
		return "", "", err
	}
	apiURL = os.Getenv("CARGOFORGE_API_URL")
	if apiURL == "" {
		apiURL = creds.APIURL
	}
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	token = os.Getenv("CARGOFORGE_TOKEN")
	if token == "" {
		token = creds.Token
	}
	return apiURL, token, nil
}
