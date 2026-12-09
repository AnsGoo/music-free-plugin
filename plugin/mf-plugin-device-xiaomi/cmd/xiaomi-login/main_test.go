package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"musicfree-plugin-device-xiaomi/internal/xiaomiauth"
)

func TestSaveLoadCredentials(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "creds.json")
	want := xiaomiauth.Credentials{
		ServiceToken: "svc", UserID: "uid", PassToken: "pass", DeviceID: "DEV",
	}
	if err := saveCredentials(path, want); err != nil {
		t.Fatalf("save: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file mode = %o, want 600", info.Mode().Perm())
	}
	got, err := loadCredentials(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if string(wantJSON) != string(gotJSON) {
		t.Fatalf("loaded %s, want %s", gotJSON, wantJSON)
	}
}

func TestLoadCredentialsRejectsMissingRenewData(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "creds.json")
	data, _ := json.Marshal(xiaomiauth.Credentials{ServiceToken: "svc", UserID: "uid"})
	_ = os.WriteFile(path, data, 0o600)
	if _, err := loadCredentials(path); err == nil {
		t.Fatal("expected error for missing passToken/deviceId")
	}
}
