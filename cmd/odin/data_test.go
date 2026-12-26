package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/arcbjorn/odin/profile"
)

// Every command has to find the data where --data says, or a backup would copy
// one database while the agent writes to another.
func TestCommandsUseTheDataDirectory(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	if _, err := profile.Scaffold(profile.ScaffoldOptions{Root: root, Name: "one", Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	inProfile := filepath.Join(root, "profiles", "one", "db.sqlite")
	common := []string{"--root", root, "--data", data, "--profile", "one"}
	if err := cmdValidate(common); err == nil {
		t.Fatal("validated without the database in the data directory")
	}
	if err := os.Rename(inProfile, filepath.Join(data, "db.sqlite")); err != nil {
		t.Fatal(err)
	}
	if err := cmdValidate(common); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if err := cmdBackup(common); err != nil {
		t.Fatalf("backup: %v", err)
	}
	copies, err := os.ReadDir(filepath.Join(data, "backups"))
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies: %v, %v", copies, err)
	}
}
