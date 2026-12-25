// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestZotioImportTags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	load := func(line string) (Config, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte("access_mode = \"conservative\"\n[zotio]\n"+line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	cfg, err := load(`import_tags = ["papio", "lit-review"]`)
	if err != nil || !reflect.DeepEqual(cfg.Zotio.ImportTags, []string{"papio", "lit-review"}) {
		t.Fatalf("import_tags = %q, %v", cfg.Zotio.ImportTags, err)
	}
	if _, err := load(`import_tags = ["papio:unavailable"]`); err == nil || !strings.Contains(err.Error(), "zotio.import_tags") {
		t.Fatalf("reserved tag error = %v, want a refusal naming zotio.import_tags", err)
	}

	// An older strict-mode binary refuses a key it does not know, so a saved
	// config names the key only when the user set it.
	cfg = Default()
	cfg.AccessMode = ModeConservative
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(saved), "import_tags") {
		t.Fatalf("a config without import tags saved the key (err %v)", err)
	}
}
