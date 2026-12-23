//go:build !windows

package main

import "errors"

func chooseFolder() (string, error) {
	return "", errors.New("the Windows Folder Picker is only available on Windows; pass -root with a folder path")
}
