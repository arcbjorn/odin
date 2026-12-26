package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A profile in an image or a mounted configuration cannot be written to. What
// the agent writes is somewhere else then, and the profile stays as it was.
func TestDataLivesOutsideOfTheProfile(t *testing.T) {
	config := "system_files = [\"SOUL.md\", \"notes/coach.md\"]\n" + minimalConfig
	root, data := writeProfile(t, "default", config, "# Assistant", false, true), t.TempDir()
	dir := filepath.Join(root, "profiles", "default")

	if _, err := LoadWithData(root, data, "default"); err == nil {
		t.Fatal("started with an empty volume")
	}
	seeded := writeProfile(t, "seed", minimalConfig, "# Seed", true, false)
	if err := os.Rename(filepath.Join(seeded, "profiles", "seed", "db.sqlite"), filepath.Join(data, "db.sqlite")); err != nil {
		t.Fatal(err)
	}
	p, err := LoadWithData(root, data, "default")
	if err != nil {
		t.Fatalf("LoadWithData: %v", err)
	}
	if err := p.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	for what, path := range map[string]string{
		"database": p.DBPath, "notes": p.NotesDir, "state": p.StateDir,
		"credentials": p.AuthPath("someone"), "backups": filepath.Join(p.DataDir, "backups"),
	} {
		if !strings.HasPrefix(path, data) {
			t.Errorf("%s would be written to %s", what, path)
		}
	}
	for what, path := range map[string]string{"skills": p.SkillsDir, "migrations": p.MigrationsDir} {
		if !strings.HasPrefix(path, dir) {
			t.Errorf("%s are read from %s", what, path)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if name := entry.Name(); name != "config.toml" && name != "SOUL.md" && name != "skills" {
			t.Errorf("%s was made in the profile", name)
		}
	}

	// What the agent noted is part of its prompt from the next turn on. A note in
	// the profile itself is not the agent's.
	if err := os.MkdirAll(filepath.Join(dir, "notes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes", "coach.md"), []byte("not mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if system, refreshed, err := p.CurrentSystem(); err != nil || refreshed || strings.Contains(system, "not mine") {
		t.Fatalf("read the note in the profile: %q, refreshed %v, %v", system, refreshed, err)
	}
	if err := os.WriteFile(filepath.Join(p.NotesDir, "coach.md"), []byte("swims on Mondays"), 0o600); err != nil {
		t.Fatal(err)
	}
	system, refreshed, err := p.CurrentSystem()
	if err != nil || !refreshed || !strings.Contains(system, "swims on Mondays") || strings.Contains(system, "not mine") {
		t.Fatalf("system = %q, refreshed %v, %v", system, refreshed, err)
	}
}

func TestWithoutADataDirectoryNothingChanges(t *testing.T) {
	root := writeProfile(t, "default", minimalConfig, "# Assistant", true, true)
	p, err := Load(root, "default")
	if err != nil {
		t.Fatal(err)
	}
	if dir := filepath.Join(root, "profiles", "default"); p.DataDir != dir || p.DBPath != filepath.Join(dir, "db.sqlite") {
		t.Fatalf("data in %s, database %s", p.DataDir, p.DBPath)
	}
}

// A volume that was not mounted must not look like an agent without a past.
func TestAMissingDataDirectoryStopsTheAgent(t *testing.T) {
	root := writeProfile(t, "default", minimalConfig, "# Assistant", true, true)
	missing := filepath.Join(t.TempDir(), "volume")
	if _, err := LoadWithData(root, missing, "default"); err == nil {
		t.Fatal("started without its data")
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("made the directory by itself")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithData(root, file, "default"); err == nil {
		t.Fatal("took a file for a directory")
	}
}
