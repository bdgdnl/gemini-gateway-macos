package main

import (
	"crypto/sha256"
	"debug/pe"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type desktopBuild struct {
	SourceArchive string
	SourceExe     string
	Endpoint      string
	Executable    string
}

func fileDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func prepareDesktop(root, source, endpoint string, log func(string)) (string, error) {
	sourceDir := filepath.Dir(source)
	dest := filepath.Join(root, "Desktop")
	if under(source, root) || under(root, sourceDir) {
		return "", errors.New("Выберите исходную установку Antigravity Desktop вне папки Gateway.")
	}
	archivePath := filepath.Join(sourceDir, "resources", "app.asar")
	data, err := os.ReadFile(archivePath)
	if err != nil {
		return "", errors.New("В папке Desktop не найден resources\\app.asar.")
	}
	exeHash, err := fileDigest(source)
	if err != nil {
		return "", err
	}
	marker := desktopBuild{sha(data), exeHash, endpoint, filepath.Base(source)}
	target := filepath.Join(dest, marker.Executable)
	var saved desktopBuild
	if readJSON(filepath.Join(dest, "gateway-copy.json"), &saved) == nil && saved == marker && regularFile(target) {
		return target, nil
	}

	patched, err := patchASAR(data, endpoint)
	if err != nil {
		return "", err
	}
	log("Подготавливаю локальную копию Antigravity Desktop. Это может занять несколько минут.")
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	fresh, err := os.MkdirTemp(root, "Preparing-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(fresh)
	if err := copyDesktopTree(sourceDir, fresh); err != nil {
		return "", fmt.Errorf("Не удалось скопировать Desktop: %w", err)
	}
	freshExe := filepath.Join(fresh, marker.Executable)
	copiedHash, err := fileDigest(freshExe)
	copiedArchive, archiveErr := fileDigest(filepath.Join(fresh, "resources", "app.asar"))
	if err != nil || archiveErr != nil || copiedHash != exeHash || copiedArchive != marker.SourceArchive {
		return "", errors.New("Desktop обновился во время копирования. Повторите запуск.")
	}
	if err := updateEmbeddedIntegrity(freshExe, patched.oldHash, patched.newHash); err != nil {
		return "", err
	}
	if err := writeLocalFile(filepath.Join(fresh, "resources", "app.asar"), patched.archive); err != nil {
		return "", err
	}
	if err := saveJSON(filepath.Join(fresh, "gateway-copy.json"), marker); err != nil {
		return "", err
	}

	backup := filepath.Join(root, "Desktop-previous")
	if _, err := os.Stat(dest); os.IsNotExist(err) && regularFile(filepath.Join(backup, marker.Executable)) {
		if err := os.Rename(backup, dest); err != nil {
			return "", err
		}
	}
	if err := os.RemoveAll(backup); err != nil {
		return "", err
	}
	if err := os.Rename(dest, backup); err != nil && !os.IsNotExist(err) {
		return "", errors.New("Завершите открытую копию Desktop и повторите запуск.")
	}
	if err := os.Rename(fresh, dest); err != nil {
		return "", errors.Join(err, os.Rename(backup, dest))
	}
	os.RemoveAll(backup)
	return target, nil
}

func copyDesktopTree(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		name := strings.ToLower(entry.Name())
		if name == "app-update.yml" || strings.HasPrefix(name, "uninstall") {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("неподдерживаемая ссылка в папке Desktop (%s)", relative)
		}
		from, err := os.Open(path)
		if err != nil {
			return err
		}
		defer from.Close()
		to, err := os.Create(target)
		if err != nil {
			return err
		}
		_, err = io.Copy(to, from)
		return errors.Join(err, to.Close())
	})
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func validateWindowsExe(path string) error {
	p, err := pe.Open(path)
	if err != nil {
		return errors.New("Выберите установленный исполняемый файл Windows.")
	}
	defer p.Close()
	if p.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
		return errors.New("Установите x64-версию Antigravity.")
	}
	return nil
}
