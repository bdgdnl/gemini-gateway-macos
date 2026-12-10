package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
)

type asarIntegrity struct {
	Algorithm string   `json:"algorithm"`
	Hash      string   `json:"hash"`
	BlockSize int      `json:"blockSize"`
	Blocks    []string `json:"blocks"`
}

type asarPatch struct {
	archive []byte
	oldHash string
	newHash string
}

func sha(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func patchASAR(archive []byte, endpoint string) (asarPatch, error) {
	var result asarPatch
	unsupported := errors.New("Формат этой версии Desktop не поддерживается (resources/app.asar, dist/lsDefaults.js).")
	if len(archive) < 16 || binary.LittleEndian.Uint32(archive[:4]) != 4 {
		return result, unsupported
	}
	base := 8 + int(binary.LittleEndian.Uint32(archive[4:8]))
	length := int(binary.LittleEndian.Uint32(archive[12:16]))
	if base > len(archive) || length < 1 || length > base-16 {
		return result, unsupported
	}
	header := archive[16 : 16+length]
	parents := make([]map[string]json.RawMessage, 4)
	var node json.RawMessage = header
	keys := []string{"files", "dist", "files", "lsDefaults.js"}
	for i, key := range keys {
		if json.Unmarshal(node, &parents[i]) != nil {
			return result, unsupported
		}
		node = parents[i][key]
	}
	var info struct {
		Offset    string         `json:"offset"`
		Size      int            `json:"size"`
		Unpacked  bool           `json:"unpacked"`
		Integrity *asarIntegrity `json:"integrity"`
	}
	if json.Unmarshal(node, &info) != nil || info.Size <= 0 || info.Unpacked {
		return result, unsupported
	}
	offset, err := strconv.Atoi(info.Offset)
	if err != nil || offset < 0 || offset > len(archive)-base || info.Size > len(archive)-base-offset {
		return result, unsupported
	}
	start := base + offset
	original := archive[start : start+info.Size]
	oldURL := []byte("'" + googleAPI + "'")
	newURL := []byte("'" + endpoint + "'")
	if bytes.Count(original, oldURL) != 1 || len(newURL) > len(oldURL) || addressPattern.FindStringSubmatch(endpoint) == nil {
		return result, unsupported
	}
	newURL = append(newURL, bytes.Repeat([]byte(" "), len(oldURL)-len(newURL))...)
	patched := bytes.Replace(original, oldURL, newURL, 1)
	if integrity := info.Integrity; integrity != nil {
		if integrity.Algorithm != "SHA256" || integrity.BlockSize <= 0 || integrity.Hash != sha(original) {
			return result, errors.New("Не удалось проверить целостность исходного lsDefaults.js.")
		}
		integrity.Hash = sha(patched)
		integrity.Blocks = nil
		for pos := 0; pos < len(patched); {
			end := pos + min(integrity.BlockSize, len(patched)-pos)
			integrity.Blocks = append(integrity.Blocks, sha(patched[pos:end]))
			pos = end
		}
		var file map[string]json.RawMessage
		json.Unmarshal(node, &file)
		file["integrity"], err = json.Marshal(integrity)
		if err != nil {
			return result, err
		}
		node, err = json.Marshal(file)
		if err != nil {
			return result, err
		}
	}
	for i := len(keys) - 1; i >= 0; i-- {
		parents[i][keys[i]] = node
		node, err = json.Marshal(parents[i])
		if err != nil {
			return result, err
		}
	}
	padded := len(node) + (-len(node) & 3)
	data := make([]byte, 16+padded+len(archive)-base)
	binary.LittleEndian.PutUint32(data[0:4], 4)
	binary.LittleEndian.PutUint32(data[4:8], uint32(8+padded))
	binary.LittleEndian.PutUint32(data[8:12], uint32(4+padded))
	binary.LittleEndian.PutUint32(data[12:16], uint32(len(node)))
	copy(data[16:], node)
	payload := data[16+padded:]
	copy(payload, archive[base:])
	copy(payload[offset:], patched)
	return asarPatch{archive: data, oldHash: sha(header), newHash: sha(node)}, nil
}
