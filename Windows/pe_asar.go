package main

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf16"
)

type embeddedASAR struct {
	File  string `json:"file"`
	Alg   string `json:"alg"`
	Value string `json:"value"`
}

func replaceIntegrityJSON(data []byte, old, updated string) ([]byte, error) {
	var values []embeddedASAR
	if json.Unmarshal(bytes.TrimRight(data, "\x00"), &values) != nil {
		return nil, errors.New("Неизвестный формат проверки ASAR в Desktop.")
	}
	for _, entry := range values {
		if strings.EqualFold(strings.ReplaceAll(entry.File, "/", "\\"), `resources\app.asar`) {
			if !strings.EqualFold(entry.Alg, "sha256") || !strings.EqualFold(entry.Value, old) ||
				bytes.Count(data, []byte(entry.Value)) != 1 {
				return nil, errors.New("Хеш исходного ASAR не совпадает с ресурсом Desktop.")
			}
			return bytes.Replace(data, []byte(entry.Value), []byte(updated), 1), nil
		}
	}
	return nil, errors.New("В ресурсе целостности Desktop отсутствует app.asar.")
}

type peResource struct {
	name   string
	offset uint32
	isDir  bool
}

func resourceDirectory(data []byte, offset uint32) ([]peResource, error) {
	invalid := errors.New("Повреждён раздел ресурсов Desktop.")
	if uint64(offset)+16 > uint64(len(data)) {
		return nil, invalid
	}
	head := data[offset : offset+16]
	count := int(binary.LittleEndian.Uint16(head[12:14])) + int(binary.LittleEndian.Uint16(head[14:16]))
	if uint64(offset)+16+uint64(count)*8 > uint64(len(data)) {
		return nil, invalid
	}
	const flag = uint32(1 << 31)
	entries := make([]peResource, 0, count)
	for i := 0; i < count; i++ {
		entry := data[int(offset)+16+i*8:][:8]
		nameOffset := binary.LittleEndian.Uint32(entry[:4])
		target := binary.LittleEndian.Uint32(entry[4:])
		item := peResource{offset: target &^ flag, isDir: target&flag != 0}
		if nameOffset&flag != 0 {
			index := int(nameOffset &^ flag)
			if index > len(data)-2 {
				return nil, invalid
			}
			length := int(binary.LittleEndian.Uint16(data[index:]))
			index += 2
			if length > (len(data)-index)/2 {
				return nil, invalid
			}
			text := make([]uint16, length)
			for i := range text {
				text[i] = binary.LittleEndian.Uint16(data[index+i*2:])
			}
			item.name = string(utf16.Decode(text))
		}
		entries = append(entries, item)
	}
	return entries, nil
}

func namedResourceDir(data []byte, offset uint32, name string) (uint32, bool, error) {
	entries, err := resourceDirectory(data, offset)
	if err != nil {
		return 0, false, err
	}
	for _, entry := range entries {
		if entry.isDir && strings.EqualFold(entry.name, name) {
			return entry.offset, true, nil
		}
	}
	return 0, false, nil
}

// Update only Electron's SHA-256 resource bytes, keeping the PE resource
// layout and any additional locale entries intact.
func updateEmbeddedIntegrity(path, old, updated string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	image, err := pe.NewFile(file)
	if err != nil {
		return fmt.Errorf("Не удалось прочитать ресурсы Desktop: %w", err)
	}
	optional, ok := image.OptionalHeader.(*pe.OptionalHeader64)
	if !ok {
		return errors.New("Ожидался 64-битный exe Desktop.")
	}
	rva := optional.DataDirectory[2].VirtualAddress
	if rva == 0 {
		return nil
	}
	var section *pe.Section
	for _, candidate := range image.Sections {
		if rva >= candidate.VirtualAddress && rva-candidate.VirtualAddress < candidate.Size {
			section = candidate
			break
		}
	}
	if section == nil || section.Size > 32<<20 {
		return errors.New("Повреждён раздел ресурсов Desktop.")
	}
	data, err := section.Data()
	if err != nil {
		return err
	}
	root := data[rva-section.VirtualAddress:]
	typ, exists, err := namedResourceDir(root, 0, "Integrity")
	if err != nil || !exists {
		return err
	}
	name, exists, err := namedResourceDir(root, typ, "ElectronAsar")
	if err != nil {
		return err
	}
	if !exists {
		return errors.New("В Desktop отсутствует ресурс ElectronAsar.")
	}
	locales, err := resourceDirectory(root, name)
	if err != nil || len(locales) == 0 {
		return errors.New("В ресурсе ElectronAsar нет данных.")
	}
	for _, entry := range locales {
		if entry.isDir || uint64(entry.offset)+16 > uint64(len(root)) {
			return errors.New("Повреждён ресурс ElectronAsar.")
		}
		value := root[entry.offset:]
		address := binary.LittleEndian.Uint32(value[:4])
		size := binary.LittleEndian.Uint32(value[4:8])
		if address < section.VirtualAddress {
			return errors.New("Повреждён адрес ресурса ElectronAsar.")
		}
		offset := address - section.VirtualAddress
		if uint64(offset)+uint64(size) > uint64(len(data)) {
			return errors.New("Повреждён размер ресурса ElectronAsar.")
		}
		replacement, err := replaceIntegrityJSON(data[offset:offset+size], old, updated)
		if err != nil {
			return err
		}
		if _, err := file.WriteAt(replacement, int64(section.Offset)+int64(offset)); err != nil {
			return err
		}
	}
	return nil
}
