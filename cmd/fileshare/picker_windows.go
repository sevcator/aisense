//go:build windows

package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

func chooseFolder() (string, error) {
	const script = `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Windows.Forms
$dialog = New-Object System.Windows.Forms.FolderBrowserDialog
try {
  $dialog.Description = 'Select the folder to share with the remote agent'
  $dialog.ShowNewFolderButton = $false
  if ($dialog.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) {
    $bytes = [System.Text.Encoding]::UTF8.GetBytes($dialog.SelectedPath)
    [Console]::Out.WriteLine([Convert]::ToBase64String($bytes))
    exit 0
  }
  exit 2
}
finally {
  $dialog.Dispose()
}
`
	cmd := exec.Command(
		"powershell.exe",
		"-NoLogo",
		"-NoProfile",
		"-STA",
		"-Command",
		script,
	)
	output, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 {
			return "", errors.New("folder selection canceled")
		}
		detail := ""
		if errors.As(err, &exitErr) {
			detail = strings.TrimSpace(string(exitErr.Stderr))
		}
		if detail != "" {
			return "", fmt.Errorf("Windows Folder Picker failed: %s", detail)
		}
		return "", fmt.Errorf("Windows Folder Picker failed: %w", err)
	}

	encoded := strings.TrimSpace(string(output))
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("Windows Folder Picker returned an invalid folder path: %w", err)
	}
	folder := strings.TrimSpace(string(decoded))
	if folder == "" {
		return "", errors.New("Windows Folder Picker returned an empty folder path")
	}
	return folder, nil
}
