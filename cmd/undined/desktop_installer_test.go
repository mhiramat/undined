package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDesktopTemplateValidation(t *testing.T) {
	root, err := findProjectRoot()
	if err != nil {
		t.Fatalf("%v", err)
	}

	templatePath := filepath.Join(root, "desktop", "undined.desktop")
	data, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatalf("failed to read desktop template: %v", err)
	}
	text := string(data)

	for _, want := range []string{
		"[Desktop Entry]",
		"Type=Application",
		"Name=UndineD",
		"Exec=undined --daemon --open-app",
		"Icon=undined",
		"StartupWMClass=UndineMail",
		"Actions=Quit;",
		"[Desktop Action Quit]",
		"Exec=undined --quit",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("desktop/undined.desktop missing %q", want)
		}
	}

	if validator, lookErr := exec.LookPath("desktop-file-validate"); lookErr == nil {
		cmd := exec.Command(validator, templatePath)
		if out, valErr := cmd.CombinedOutput(); valErr != nil {
			t.Fatalf("desktop-file-validate %s failed: %v\n%s", templatePath, valErr, string(out))
		}
	}
}

func TestDesktopInstallerHelpAndPermissions(t *testing.T) {
	root, err := findProjectRoot()
	if err != nil {
		t.Fatalf("%v", err)
	}

	scriptPath := filepath.Join(root, "scripts", "install_desktop.sh")
	info, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatalf("stat %s failed: %v", scriptPath, err)
	}
	if info.Mode()&0111 == 0 {
		t.Errorf("expected %s to be executable, mode=%v", scriptPath, info.Mode())
	}

	cmd := exec.Command(scriptPath, "--help")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s --help failed: %v\n%s", scriptPath, err, string(out))
	}
	for _, want := range []string{"--bin", "--browser", "--data-dir", "--uninstall"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("--help output missing %q:\n%s", want, string(out))
		}
	}
}

func TestDesktopInstallerInstallAndUninstall(t *testing.T) {
	root, err := findProjectRoot()
	if err != nil {
		t.Fatalf("%v", err)
	}

	scriptPath := filepath.Join(root, "scripts", "install_desktop.sh")
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "share")
	fakeBin := filepath.Join(tmpDir, "undined")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatalf("failed to write fake binary: %v", err)
	}

	installCmd := exec.Command(scriptPath,
		"--data-dir", dataDir,
		"--bin", fakeBin,
		"--browser", "google-chrome",
		"--quiet",
	)
	if out, err := installCmd.CombinedOutput(); err != nil {
		t.Fatalf("install_desktop.sh failed: %v\n%s", err, string(out))
	}

	pngTarget := filepath.Join(dataDir, "icons", "hicolor", "512x512", "apps", "undined.png")
	svgTarget := filepath.Join(dataDir, "icons", "hicolor", "scalable", "apps", "undined.svg")
	desktopTarget := filepath.Join(dataDir, "applications", "undined.desktop")

	wantPNG, err := os.ReadFile(filepath.Join(root, "frontend", "icon.png"))
	if err != nil {
		t.Fatalf("read frontend/icon.png failed: %v", err)
	}
	gotPNG, err := os.ReadFile(pngTarget)
	if err != nil {
		t.Fatalf("read installed undined.png failed: %v", err)
	}
	if !bytes.Equal(gotPNG, wantPNG) {
		t.Errorf("installed undined.png differs from frontend/icon.png")
	}

	wantSVG, err := os.ReadFile(filepath.Join(root, "frontend", "favicon.svg"))
	if err != nil {
		t.Fatalf("read frontend/favicon.svg failed: %v", err)
	}
	gotSVG, err := os.ReadFile(svgTarget)
	if err != nil {
		t.Fatalf("read installed undined.svg failed: %v", err)
	}
	if !bytes.Equal(gotSVG, wantSVG) {
		t.Errorf("installed undined.svg differs from frontend/favicon.svg")
	}

	desktopInfo, err := os.Stat(desktopTarget)
	if err != nil {
		t.Fatalf("stat installed desktop file failed: %v", err)
	}
	if desktopInfo.Mode().Perm() != 0644 {
		t.Errorf("installed desktop file mode = %#o, want 0644", desktopInfo.Mode().Perm())
	}

	desktopData, err := os.ReadFile(desktopTarget)
	if err != nil {
		t.Fatalf("read installed desktop file failed: %v", err)
	}
	desktopText := string(desktopData)
	expectedBinArg := fakeBin
	if strings.ContainsAny(expectedBinArg, " \t") {
		expectedBinArg = `"` + expectedBinArg + `"`
	}
	for _, want := range []string{
		"Exec=" + expectedBinArg + " --daemon --open-app --browser google-chrome",
		"Icon=undined",
		"StartupWMClass=UndineMail",
		"[Desktop Action Quit]",
		"Exec=" + expectedBinArg + " --quit",
	} {
		if !strings.Contains(desktopText, want) {
			t.Errorf("installed undined.desktop missing %q:\n%s", want, desktopText)
		}
	}

	if validator, lookErr := exec.LookPath("desktop-file-validate"); lookErr == nil {
		cmd := exec.Command(validator, desktopTarget)
		if out, valErr := cmd.CombinedOutput(); valErr != nil {
			t.Fatalf("desktop-file-validate %s failed: %v\n%s", desktopTarget, valErr, string(out))
		}
	}

	uninstallCmd := exec.Command(scriptPath, "--data-dir", dataDir, "--uninstall", "--quiet")
	if out, err := uninstallCmd.CombinedOutput(); err != nil {
		t.Fatalf("install_desktop.sh --uninstall failed: %v\n%s", err, string(out))
	}

	for _, removed := range []string{desktopTarget, pngTarget, svgTarget} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed after --uninstall", removed)
		}
	}
}

func TestDesktopInstallerEscapingAndRelativeDataDir(t *testing.T) {
	root, err := findProjectRoot()
	if err != nil {
		t.Fatalf("%v", err)
	}

	scriptPath := filepath.Join(root, "scripts", "install_desktop.sh")
	tmpDir := t.TempDir()
	spacedDir := filepath.Join(tmpDir, "My Bin 100%")
	if err := os.MkdirAll(spacedDir, 0755); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	fakeBin := filepath.Join(spacedDir, "undined")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatalf("WriteFile fakeBin failed: %v", err)
	}

	relDataDir := filepath.Join(tmpDir, "xdg-share")
	if err := os.MkdirAll(relDataDir, 0755); err != nil {
		t.Fatalf("MkdirAll relDataDir failed: %v", err)
	}

	installCmd := exec.Command(scriptPath,
		"--data-dir", ".",
		"--bin", fakeBin,
		"--browser", "/opt/My Browser/chrome%20app",
		"--quiet",
	)
	installCmd.Dir = relDataDir
	if out, err := installCmd.CombinedOutput(); err != nil {
		t.Fatalf("install_desktop.sh with spaces failed: %v\n%s", err, string(out))
	}

	desktopTarget := filepath.Join(relDataDir, "applications", "undined.desktop")
	data, err := os.ReadFile(desktopTarget)
	if err != nil {
		t.Fatalf("ReadFile %s failed: %v", desktopTarget, err)
	}
	text := string(data)
	wantExec := `Exec="` + strings.ReplaceAll(fakeBin, "%", "%%") + `" --daemon --open-app --browser "/opt/My Browser/chrome%%20app"`
	if !strings.Contains(text, wantExec) {
		t.Errorf("desktop file Exec mismatch:\ngot:\n%s\nwant substring:\n%s", text, wantExec)
	}

	if validator, lookErr := exec.LookPath("desktop-file-validate"); lookErr == nil {
		cmd := exec.Command(validator, desktopTarget)
		if out, valErr := cmd.CombinedOutput(); valErr != nil {
			t.Fatalf("desktop-file-validate %s failed: %v\n%s", desktopTarget, valErr, string(out))
		}
	}
}
