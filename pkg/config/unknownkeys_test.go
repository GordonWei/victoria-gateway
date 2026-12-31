package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoad_UnknownKeyIsAnError(t *testing.T) {
	for body, ok := range map[string]bool{
		"":                            true,
		"listen_addr: \":8090\"\n":    true,
		"webui_atuh: {username: a}\n": false,
		"loki: {urll: x}\n":           false,
	} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); (err == nil) != ok {
			t.Errorf("Load(%q) err = %v, want ok=%v", body, err, ok)
		}
	}
}
