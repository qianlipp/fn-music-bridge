package service

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func bindingVault(t *testing.T, dir string) *credentialVault {
	t.Helper()
	v, err := openCredentialVault(filepath.Join(dir, "credentials.enc"), filepath.Join(dir, "credentials.key"))
	if err != nil {
		t.Fatal("cannot open test vault")
	}
	return v
}

func TestVaultBindingRestartAndIsolation(t *testing.T) {
	dir := t.TempDir()
	v := bindingVault(t, dir)
	const password, token = "fixture-local-password", "fixture-music-token"
	user := map[string]any{
		"role": "member", "accessCode": "fixture-gateway-code", "email": "fixture-contact",
		"extra": map[string]any{"token": "fixture-other-token"},
	}
	if err := v.putBound(" Alice ", password, token, user); err != nil {
		t.Fatal("cannot store music binding")
	}
	user["role"] = "admin"
	raw, err := os.ReadFile(v.dataPath)
	if err != nil || bytes.Contains(raw, []byte(password)) || bytes.Contains(raw, []byte(token)) {
		t.Fatal("missing ciphertext or exposed credentials")
	}
	info, err := os.Stat(v.dataPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("unexpected vault permissions")
	}
	plain, err := decrypt(v.key, raw)
	if err != nil {
		t.Fatal("cannot decrypt test vault")
	}
	var stored map[string]map[string]string
	want := map[string]string{"password": password, "token": token, "role": "member"}
	if json.Unmarshal(plain, &stored) != nil || len(stored) != 1 || !reflect.DeepEqual(stored["alice"], want) {
		t.Fatal("unexpected data in encrypted binding")
	}
	for _, vault := range []*credentialVault{v, bindingVault(t, dir)} {
		if p, ok := vault.get("ALICE"); !ok || p != password {
			t.Fatal("existing protocol credential lookup failed")
		}
		for _, bad := range [][2]string{{"alice", ""}, {"alice", "fixture-wrong-password"}, {"bob", password}} {
			session, ok := vault.binding(bad[0]).session(bad[0], bad[1])
			if ok || !reflect.DeepEqual(session, authSession{}) {
				t.Fatal("invalid credentials returned session data")
			}
		}
		for i := 0; i < 2; i++ {
			session, ok := vault.binding(" ALICE ").session(" ALICE ", password)
			if !ok || session.Username != "alice" || session.Password != password || session.Token != token ||
				!reflect.DeepEqual(session.User, map[string]any{"role": "member"}) {
				t.Fatal("music session changed or retained private metadata")
			}
			session.User["role"] = "admin"
		}
	}
}

func TestVaultBindingLegacyAndRevocation(t *testing.T) {
	dir := t.TempDir()
	v := bindingVault(t, dir)
	legacy := map[string]string{"alice": "fixture-old-pass", "bob": "fixture-other-pass"}
	plain, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal("cannot encode legacy fixture")
	}
	data, err := encrypt(v.key, plain)
	if err != nil || writeAtomic(v.dataPath, data, 0o600) != nil {
		t.Fatal("cannot write encrypted legacy fixture")
	}
	v = bindingVault(t, dir)
	if p, ok := v.get("alice"); !ok || p != legacy["alice"] {
		t.Fatal("legacy account unreadable")
	}
	if _, ok := v.binding("alice").session("alice", legacy["alice"]); ok {
		t.Fatal("legacy password incorrectly treated as a session")
	}
	if v.putBound("alice", legacy["alice"], "fixture-token-one", nil) != nil ||
		v.putBound("Alice", "fixture-new-pass", "fixture-token-two", nil) != nil {
		t.Fatal("cannot replace a binding")
	}
	v = bindingVault(t, dir)
	if _, ok := v.binding("alice").session("alice", legacy["alice"]); ok {
		t.Fatal("old password still accepted after rebinding")
	}
	if session, ok := v.binding("alice").session("alice", "fixture-new-pass"); !ok || session.Token != "fixture-token-two" {
		t.Fatal("replacement session was not persisted")
	}
	if !reflect.DeepEqual(v.usernames(), []string{"alice", "bob"}) {
		t.Fatal("mixed vault lost account names")
	}
	if v.put("alice", "fixture-new-pass") == nil {
		t.Fatal("player login replaced a desktop binding")
	}
	v = bindingVault(t, dir)
	if _, ok := v.binding("alice").session("alice", "fixture-new-pass"); !ok {
		t.Fatal("lost binding after a concurrent password login")
	}
	if v.putBound("alice", "fixture-new-pass", "fixture-token-three", nil) != nil {
		t.Fatal("cannot enroll before removal")
	}
	if removed, err := v.delete(" AlIce "); !removed || err != nil {
		t.Fatal("cannot remove binding")
	}
	v = bindingVault(t, dir)
	if _, ok := v.binding("alice").session("alice", "fixture-new-pass"); ok {
		t.Fatal("deleted session restored")
	}
	if _, ok := v.get("alice"); ok {
		t.Fatal("deleted password restored")
	}
	if p, ok := v.get("Bob"); !ok || p != legacy["bob"] {
		t.Fatal("other legacy account affected")
	}
}

func TestVaultBindingRollback(t *testing.T) {
	dir := t.TempDir()
	v := bindingVault(t, dir)
	if v.putBound("alice", "fixture-pass", "fixture-token", nil) != nil {
		t.Fatal("cannot prepare initial binding")
	}
	for _, invalid := range [][3]string{
		{" ", "fixture-pass", "fixture-token"}, {"alice", "", "fixture-token"},
		{"alice", "fixture-pass", "  "}, {"alice", "fixture-pass", "invalid\nheader"},
	} {
		if v.putBound(invalid[0], invalid[1], invalid[2], nil) == nil {
			t.Fatal("invalid binding accepted")
		}
	}
	// Force atomic rename to fail even under a privileged test runner.
	v.dataPath = filepath.Join(dir, "directory")
	if os.Mkdir(v.dataPath, 0o700) != nil {
		t.Fatal("cannot prepare write failure")
	}
	if v.putBound("alice", "fixture-replaced", "fixture-next", nil) == nil ||
		v.putBound("bob", "fixture-added", "fixture-other", nil) == nil ||
		v.put("alice", "fixture-overwrite") == nil {
		t.Fatal("failed write unexpectedly succeeded")
	}
	if removed, err := v.delete("alice"); removed || err == nil {
		t.Fatal("failed deletion unexpectedly succeeded")
	}
	for _, vault := range []*credentialVault{v, bindingVault(t, dir)} {
		session, ok := vault.binding("alice").session("alice", "fixture-pass")
		if !ok || session.Token != "fixture-token" || !reflect.DeepEqual(vault.usernames(), []string{"alice"}) {
			t.Fatal("failed transaction modified a binding")
		}
	}
}
