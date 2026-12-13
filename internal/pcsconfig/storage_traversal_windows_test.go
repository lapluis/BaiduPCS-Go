package pcsconfig

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// Junctions allow this case to run without the Windows symlink privilege.
func TestMissingConfigParentAfterJunctionTraversal(t *testing.T) {
	root := configFixtureRoot(t)
	branch := filepath.Join(root, "physical", "branch")
	if err := os.MkdirAll(branch, 0700); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(root, "redirect")
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"New-Item -ItemType Junction -Path $env:PCS_CONFIG_JUNCTION -Target $env:PCS_CONFIG_BRANCH -ErrorAction Stop | Out-Null")
	cmd.Env = append(os.Environ(), "PCS_CONFIG_JUNCTION="+junction, "PCS_CONFIG_BRANCH="+branch)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create junction: %v %s", err, out)
	}
	// Windows may find this unrelated file if it collapses redirect\.. first.
	unrelated := filepath.Join(root, "future", "config.json")
	if err := os.MkdirAll(filepath.Dir(unrelated), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelated, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	path := junction + `\..\future\config.json`
	want := filepath.Join(root, "physical", "future", "config.json")
	if got, err := ResolveConfigDestination(path); err != nil || got != want {
		t.Fatalf("resolved=%q want=%q err=%v", got, want, err)
	}
	const saved = `{"appid":77}`
	if err := SaveConfigData(path, []byte(saved)); err != nil {
		t.Fatal(err)
	}
	c := NewConfig(path)
	defer c.Close()
	if err := c.Init(); err != nil || c.AppID != 77 {
		t.Fatalf("load after save: appid=%d err=%v", c.AppID, err)
	}
	for file, expected := range map[string]string{want: saved, unrelated: "keep"} {
		if got, err := os.ReadFile(file); err != nil || string(got) != expected {
			t.Fatalf("unexpected content at %s: %q %v", file, got, err)
		}
	}
}
