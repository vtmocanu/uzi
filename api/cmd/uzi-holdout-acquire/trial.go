package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"io"
	"strconv"
	"strings"
)

const maxTrialPatchBytes = 2 << 20
const maxPatchExpansion = 64 << 20

func reconstructTrial(ctx context.Context, dir string, req request) bool {
	if !validPin(req.sha) || !validPin(req.treeSHA) || !boundedBinaryPatch(req.patch) {
		return false
	}
	if git(ctx, dir, nil, "read-tree", req.sha).Run() != nil {
		return false
	}
	if len(req.patch) != 0 {
		check := git(ctx, dir, bytes.NewReader(req.patch), "apply", "--cached", "--check", "--binary", "--whitespace=nowarn", "-")
		apply := git(ctx, dir, bytes.NewReader(req.patch), "apply", "--cached", "--binary", "--whitespace=nowarn", "-")
		if check.Run() != nil || apply.Run() != nil {
			return false
		}
	}
	tree, err := git(ctx, dir, nil, "write-tree").Output()
	return err == nil && string(tree) == req.treeSHA+"\n"
}

func boundedBinaryPatch(patch []byte) bool {
	if len(patch) > maxTrialPatchBytes {
		return false
	}
	lines := strings.Split(string(patch), "\n")
	remaining := uint64(maxPatchExpansion)
	for i := 0; i < len(lines); i++ {
		if lines[i] != "GIT binary patch" {
			continue
		}
		i++
		for i < len(lines) {
			kind, count, ok := strings.Cut(lines[i], " ")
			if !ok || (kind != "literal" && kind != "delta") {
				i--
				break
			}
			size, err := strconv.ParseUint(count, 10, 32)
			if err != nil || size > remaining {
				return false
			}
			remaining -= size
			var compressed []byte
			for i++; i < len(lines) && lines[i] != ""; i++ {
				decoded := decodePatch85(lines[i])
				if decoded == nil {
					return false
				}
				compressed = append(compressed, decoded...)
			}
			z, err := zlib.NewReader(bytes.NewReader(compressed))
			if err != nil {
				return false
			}
			limited := &io.LimitedReader{R: z, N: int64(size) + 1}
			if kind == "delta" {
				var header [20]byte
				n, _ := io.ReadFull(limited, header[:])
				_, used := binary.Uvarint(header[:n])
				if used <= 0 {
					_ = z.Close()
					return false
				}
				target, consumed := binary.Uvarint(header[used:n])
				if consumed <= 0 || target > remaining {
					_ = z.Close()
					return false
				}
				remaining -= target
			}
			_, err = io.Copy(io.Discard, limited)
			_ = z.Close()
			if err != nil || limited.N != 1 {
				return false
			}
			i++
		}
	}
	return true
}

func decodePatch85(line string) []byte {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~"
	if len(line) == 0 {
		return nil
	}
	var size int
	switch {
	case line[0] >= 'A' && line[0] <= 'Z':
		size = int(line[0]-'A') + 1
	case line[0] >= 'a' && line[0] <= 'z':
		size = int(line[0]-'a') + 27
	default:
		return nil
	}
	groups := (size + 3) / 4
	if len(line) != 1+groups*5 {
		return nil
	}
	dst := make([]byte, groups*4)
	for group := range groups {
		var value uint64
		for j := range 5 {
			digit := strings.IndexByte(alphabet, line[1+group*5+j])
			if digit < 0 {
				return nil
			}
			value = value*85 + uint64(digit)
		}
		if value > 0xffffffff {
			return nil
		}
		binary.BigEndian.PutUint32(dst[group*4:], uint32(value))
	}
	return dst[:size]
}
