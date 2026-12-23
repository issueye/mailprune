package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/secretbox"
)

// Network proxy persistence (P17). The global proxy lives in
// app_settings as JSON; per-account custom proxies live in account
// columns. Passwords are secretbox-encrypted in both places and
// only ever leave masked, except through the *ForConnection reads
// the mailbox layer uses right before dialing.

// globalProxyKey is the app_settings key for the global proxy.
const globalProxyKey = "global_proxy"

type globalProxyRecord struct {
	Kind              mail.ProxyKind `json:"kind"`
	Host              string         `json:"host"`
	Port              int            `json:"port"`
	Username          string         `json:"username"`
	PasswordEncrypted string         `json:"passwordEncrypted,omitempty"`
}

// proxyFields normalizes settings proxy fields for storage: only a
// custom mode keeps endpoint fields; inherit/direct store blanks so
// no stale endpoint (or password) lingers.
func proxyFields(settings mail.Settings) (mode mail.ProxyMode, p mail.Proxy) {
	mode = settings.ProxyMode
	if mode == "" {
		mode = mail.ProxyInherit
	}
	if mode != mail.ProxyCustom {
		return mode, mail.Proxy{}
	}
	return mode, settings.Proxy
}

// encryptProxyPassword encrypts a typed proxy password; empty stays
// empty (callers decide keep-vs-clear on update).
func (s *Store) encryptProxyPassword(password string) (string, error) {
	if password == "" {
		return "", nil
	}
	return s.box.Encrypt(password)
}

// GlobalProxy returns the global proxy with the password masked out
// (zero Proxy = direct, the default) plus its mask for the UI.
func (s *Store) GlobalProxy() (mail.Proxy, string, error) {
	rec, err := s.globalProxyRecord()
	if err != nil {
		return mail.Proxy{}, "", err
	}
	p := mail.Proxy{Kind: rec.Kind, Host: rec.Host, Port: rec.Port, Username: rec.Username}
	mask := ""
	if rec.PasswordEncrypted != "" {
		plain, err := s.box.Decrypt(rec.PasswordEncrypted)
		if err != nil {
			return p, "解密失败", nil
		}
		mask = secretbox.Mask(plain)
	}
	return p, mask, nil
}

// GlobalProxyForConnection returns the global proxy with its
// password decrypted, for the connection path alone. Never log it.
func (s *Store) GlobalProxyForConnection() (mail.Proxy, error) {
	rec, err := s.globalProxyRecord()
	if err != nil {
		return mail.Proxy{}, err
	}
	p := mail.Proxy{Kind: rec.Kind, Host: rec.Host, Port: rec.Port, Username: rec.Username}
	if rec.PasswordEncrypted != "" {
		if p.Password, err = s.decryptSecret(rec.PasswordEncrypted); err != nil {
			return mail.Proxy{}, err
		}
	}
	return p, nil
}

func (s *Store) globalProxyRecord() (globalProxyRecord, error) {
	var raw string
	err := s.db.QueryRow(`SELECT value FROM app_settings WHERE key=?`, globalProxyKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || raw == "" {
		return globalProxyRecord{}, nil
	}
	if err != nil {
		return globalProxyRecord{}, err
	}
	var rec globalProxyRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return globalProxyRecord{}, fmt.Errorf("store: global proxy record corrupt: %w", err)
	}
	return rec, nil
}

// SetGlobalProxy stores the global proxy. An empty password keeps
// the stored one (the UI never sees it back, so re-saving the form
// must not wipe it); a zero proxy clears the setting entirely
// (direct). To remove only the password, clear then re-add.
func (s *Store) SetGlobalProxy(p mail.Proxy) error {
	if !p.Enabled() {
		_, err := s.db.Exec(`DELETE FROM app_settings WHERE key=?`, globalProxyKey)
		return err
	}
	rec := globalProxyRecord{Kind: p.Kind, Host: p.Host, Port: p.Port, Username: p.Username}
	if p.Password != "" {
		encrypted, err := s.box.Encrypt(p.Password)
		if err != nil {
			return err
		}
		rec.PasswordEncrypted = encrypted
	} else if old, err := s.globalProxyRecord(); err == nil {
		rec.PasswordEncrypted = old.PasswordEncrypted
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO app_settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, globalProxyKey, string(raw))
	return err
}

// ProxyPassword returns the account's decrypted custom proxy
// password for the connection path alone ("" when none stored).
func (s *Store) ProxyPassword(id int64) (string, error) {
	var encrypted string
	err := s.db.QueryRow(`SELECT proxy_password_encrypted FROM accounts WHERE id=?`, id).Scan(&encrypted)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if encrypted == "" {
		return "", nil
	}
	return s.decryptSecret(encrypted)
}
