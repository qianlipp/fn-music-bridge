package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Only a music session belongs here. Never persist the gateway access code
// or the upstream user object, which can carry unrelated private fields.
type vaultEntry struct {
	Password string `json:"password"`
	Token    string `json:"token"`
	Role     string `json:"role,omitempty"`
}

// Keep password-only entries in the original string format, including after
// the last bound account has been removed from the shared encrypted file.
func (entry vaultEntry) MarshalJSON() ([]byte, error) {
	if entry.Token == "" {
		return json.Marshal(entry.Password)
	}
	type record vaultEntry
	return json.Marshal(record(entry))
}

func (entry *vaultEntry) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		*entry = vaultEntry{}
		return json.Unmarshal(data, &entry.Password)
	}
	type record vaultEntry
	var bound record
	if json.Unmarshal(data, &bound) != nil || bound.Password == "" || strings.TrimSpace(bound.Token) == "" {
		return errors.New("invalid music binding")
	}
	*entry = vaultEntry(bound)
	return nil
}

type credentialVault struct {
	mu       sync.RWMutex
	dataPath string
	keyPath  string
	key      []byte
	entries  map[string]vaultEntry
}

func openCredentialVault(dataPath, keyPath string) (*credentialVault, error) {
	key, err := loadOrCreateKey(keyPath)
	if err != nil {
		return nil, err
	}
	vault := &credentialVault{dataPath: dataPath, keyPath: keyPath, key: key, entries: map[string]vaultEntry{}}
	if err := vault.load(); err != nil {
		return nil, err
	}
	return vault, nil
}

func loadOrCreateKey(path string) ([]byte, error) {
	if key, err := os.ReadFile(path); err == nil {
		if len(key) != 32 {
			return nil, fmt.Errorf("credential key must contain 32 bytes")
		}
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := writeAtomic(path, key, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

func (v *credentialVault) load() error {
	ciphertext, err := os.ReadFile(v.dataPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	plaintext, err := decrypt(v.key, ciphertext)
	if err != nil {
		return fmt.Errorf("decrypt credential vault: %w", err)
	}
	if err := json.Unmarshal(plaintext, &v.entries); err != nil || v.entries == nil {
		return errors.New("invalid credential vault")
	}
	return nil
}

func (v *credentialVault) get(username string) (string, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	entry, ok := v.entries[normalizeUsername(username)]
	return entry.Password, ok
}

func (v *credentialVault) put(username, password string) error {
	return v.store(username, vaultEntry{Password: password})
}

func (v *credentialVault) putBound(username, password, token string, user map[string]any) error {
	if strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n") {
		return errors.New("valid music session required")
	}
	role, _ := user["role"].(string)
	return v.store(username, vaultEntry{Password: password, Token: token, Role: role})
}

func (v *credentialVault) binding(username string) vaultEntry {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.entries[normalizeUsername(username)]
}

func (v *credentialVault) hasBindings() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, entry := range v.entries {
		if entry.Token != "" {
			return true
		}
	}
	return false
}

func (entry vaultEntry) session(username, password string) (authSession, bool) {
	if entry.Token == "" || subtle.ConstantTimeCompare([]byte(password), []byte(entry.Password)) != 1 {
		return authSession{}, false
	}
	user := make(map[string]any)
	if entry.Role != "" {
		user["role"] = entry.Role
	}
	return authSession{bound: true, Username: normalizeUsername(username), Password: entry.Password, Token: entry.Token, User: user}, true
}

func (v *credentialVault) store(username string, entry vaultEntry) error {
	username = normalizeUsername(username)
	if username == "" || entry.Password == "" {
		return errors.New("username and password are required")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	previous, existed := v.entries[username]
	// A concurrent password login must never replace a newer desktop binding.
	if previous.Token != "" && entry.Token == "" {
		return errors.New("remove the existing access-code binding first")
	}
	v.entries[username] = entry
	if err := v.persistLocked(); err != nil {
		if existed {
			v.entries[username] = previous
		} else {
			delete(v.entries, username)
		}
		return err
	}
	return nil
}

func (v *credentialVault) delete(username string) (bool, error) {
	username = normalizeUsername(username)
	if username == "" {
		return false, errors.New("username is required")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	previous, existed := v.entries[username]
	if !existed {
		return false, nil
	}
	delete(v.entries, username)
	if err := v.persistLocked(); err != nil {
		v.entries[username] = previous
		return false, err
	}
	return true, nil
}

func (v *credentialVault) persistLocked() error {
	plaintext, err := json.Marshal(v.entries)
	if err != nil {
		return err
	}
	ciphertext, err := encrypt(v.key, plaintext)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(v.dataPath), 0o700); err != nil {
		return err
	}
	return writeAtomic(v.dataPath, ciphertext, 0o600)
}

func (v *credentialVault) usernames() []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	usernames := make([]string, 0, len(v.entries))
	for username := range v.entries {
		usernames = append(usernames, username)
	}
	sort.Strings(usernames)
	return usernames
}

func normalizeUsername(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func encrypt(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

func decrypt(key, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return nil, errors.New("credential vault is truncated")
	}
	nonce, payload := ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():]
	return gcm.Open(nil, nonce, payload, nil)
}

func writeAtomic(path string, contents []byte, mode os.FileMode) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".yinqiao-credential-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := temp.Write(contents); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}
