package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

func selectorFromSig(sig string) string {
	h := keccak256([]byte(sig))
	return hex.EncodeToString(h[:4])
}

func encodeABI(methodSig string, args []any) (string, error) {
	if !strings.Contains(methodSig, "(") {
		methodSig += "()"
	}
	open := strings.Index(methodSig, "(")
	closeIdx := strings.LastIndex(methodSig, ")")
	if open < 0 || closeIdx < open {
		return "", fmt.Errorf("invalid method signature: %s", methodSig)
	}
	typesStr := strings.TrimSpace(methodSig[open+1 : closeIdx])
	var types []string
	if typesStr != "" {
		for _, t := range strings.Split(typesStr, ",") {
			types = append(types, strings.TrimSpace(t))
		}
	}
	if len(types) != len(args) {
		return "", fmt.Errorf("method expects %d args, got %d", len(types), len(args))
	}
	head := make([]string, len(types))
	tailParts := make([]string, len(types))
	offset := 32 * len(types)
	for i, typ := range types {
		enc, dynamic, err := encodeValue(typ, args[i])
		if err != nil {
			return "", fmt.Errorf("arg %d (%s): %w", i, typ, err)
		}
		if dynamic {
			head[i] = fmt.Sprintf("%064x", offset)
			tailParts[i] = enc
			offset += len(enc) / 2
		} else {
			head[i] = enc
			tailParts[i] = ""
		}
	}
	return "0x" + selectorFromSig(methodSig) + strings.Join(head, "") + strings.Join(tailParts, ""), nil
}

func padLeft32(hexStr string) string {
	if len(hexStr) >= 64 {
		return hexStr[len(hexStr)-64:]
	}
	return strings.Repeat("0", 64-len(hexStr)) + hexStr
}

func encodeUintBig(v *big.Int, bits int, signed bool) (string, error) {
	if v == nil {
		return "", fmt.Errorf("nil number")
	}
	if signed {
		if v.Sign() < 0 {
			mod := new(big.Int).Lsh(big.NewInt(1), uint(bits))
			v = new(big.Int).Add(v, mod)
		} else if v.BitLen() > bits-1 {
			return "", fmt.Errorf("int%d overflow", bits)
		}
	} else if v.Sign() < 0 || v.BitLen() > bits {
		return "", fmt.Errorf("uint%d out of range", bits)
	}
	return padLeft32(fmt.Sprintf("%x", v)), nil
}

func toBig(v any) (*big.Int, error) {
	switch t := v.(type) {
	case float64:
		if t != float64(int64(t)) {
			return nil, fmt.Errorf("non-integer number")
		}
		return big.NewInt(int64(t)), nil
	case json.Number:
		n, ok := new(big.Int).SetString(t.String(), 10)
		if !ok {
			return nil, fmt.Errorf("invalid number %q", t.String())
		}
		return n, nil
	case string:
		s := strings.TrimSpace(t)
		if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
			n, ok := new(big.Int).SetString(s[2:], 16)
			if !ok {
				return nil, fmt.Errorf("invalid hex number %q", s)
			}
			return n, nil
		}
		n, ok := new(big.Int).SetString(s, 10)
		if !ok {
			return nil, fmt.Errorf("invalid number %q", s)
		}
		return n, nil
	default:
		return nil, fmt.Errorf("unsupported number type %T", v)
	}
}

func parseType(typ string) (string, int, error) {
	typ = strings.TrimSpace(typ)
	if strings.HasSuffix(typ, "]") {
		return "", 0, fmt.Errorf("array types not supported in minimal ABI encoder")
	}
	if strings.HasPrefix(typ, "uint") {
		bits := 256
		if len(typ) > 4 {
			n, err := strconv.Atoi(typ[4:])
			if err != nil {
				return "", 0, fmt.Errorf("bad type %s", typ)
			}
			bits = n
		}
		return "uint", bits, nil
	}
	if strings.HasPrefix(typ, "int") {
		bits := 256
		if len(typ) > 3 {
			n, err := strconv.Atoi(typ[3:])
			if err != nil {
				return "", 0, fmt.Errorf("bad type %s", typ)
			}
			bits = n
		}
		return "int", bits, nil
	}
	if strings.HasPrefix(typ, "bytes") && len(typ) > 5 {
		n, err := strconv.Atoi(typ[5:])
		if err != nil || n < 1 || n > 32 {
			return "", 0, fmt.Errorf("bad type %s", typ)
		}
		return "fixedbytes", n, nil
	}
	switch typ {
	case "address", "bool", "bytes", "string":
		return typ, 0, nil
	}
	return "", 0, fmt.Errorf("unsupported type %s", typ)
}

func encodeValue(typ string, val any) (string, bool, error) {
	kind, size, err := parseType(typ)
	if err != nil {
		return "", false, err
	}
	switch kind {
	case "uint":
		n, err := toBig(val)
		if err != nil {
			return "", false, err
		}
		s, err := encodeUintBig(n, size, false)
		return s, false, err
	case "int":
		n, err := toBig(val)
		if err != nil {
			return "", false, err
		}
		s, err := encodeUintBig(n, size, true)
		return s, false, err
	case "bool":
		b, ok := val.(bool)
		if !ok {
			return "", false, fmt.Errorf("expected bool")
		}
		if b {
			return padLeft32("1"), false, nil
		}
		return padLeft32("0"), false, nil
	case "address":
		s, ok := val.(string)
		if !ok {
			return "", false, fmt.Errorf("expected address string")
		}
		s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
		if len(s) != 40 {
			return "", false, fmt.Errorf("invalid address length")
		}
		if _, err := hex.DecodeString(s); err != nil {
			return "", false, fmt.Errorf("invalid address hex")
		}
		return strings.Repeat("0", 24) + strings.ToLower(s), false, nil
	case "fixedbytes":
		s, ok := val.(string)
		if !ok {
			return "", false, fmt.Errorf("expected hex string")
		}
		s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
		b, err := hex.DecodeString(s)
		if err != nil {
			return "", false, fmt.Errorf("invalid bytes hex")
		}
		if len(b) > size {
			return "", false, fmt.Errorf("bytes%d too long", size)
		}
		out := hex.EncodeToString(b)
		return out + strings.Repeat("0", 64-len(out)), false, nil
	case "bytes", "string":
		var b []byte
		if kind == "bytes" {
			s, ok := val.(string)
			if !ok {
				return "", false, fmt.Errorf("expected hex string for bytes")
			}
			s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
			b, err = hex.DecodeString(s)
			if err != nil {
				return "", false, fmt.Errorf("invalid bytes hex")
			}
		} else {
			s, ok := val.(string)
			if !ok {
				return "", false, fmt.Errorf("expected string")
			}
			b = []byte(s)
		}
		data := hex.EncodeToString(b)
		if rem := len(data) % 64; rem != 0 {
			data += strings.Repeat("0", 64-rem)
		}
		return padLeft32(fmt.Sprintf("%x", len(b))) + data, true, nil
	}
	return "", false, fmt.Errorf("unsupported type %s", typ)
}

func decodeABI(outputs []string, resultHex string) ([]any, error) {
	h := strings.TrimPrefix(strings.TrimPrefix(resultHex, "0x"), "0X")
	if h == "" {
		return []any{}, nil
	}
	raw, err := hex.DecodeString(h)
	if err != nil {
		return nil, fmt.Errorf("invalid result hex: %w", err)
	}
	if len(outputs) == 0 {
		return nil, nil
	}
	word := func(i int) []byte {
		start := i * 32
		if start+32 > len(raw) {
			return make([]byte, 32)
		}
		return raw[start : start+32]
	}
	readUint := func(b []byte) *big.Int { return new(big.Int).SetBytes(b) }
	out := make([]any, len(outputs))
	for i, typ := range outputs {
		kind, size, err := parseType(typ)
		if err != nil {
			return nil, fmt.Errorf("output %d: %w", i, err)
		}
		switch kind {
		case "uint":
			out[i] = readUint(word(i)).String()
		case "int":
			n := readUint(word(i))
			if n.Bit(size-1) == 1 && size > 1 {
				mod := new(big.Int).Lsh(big.NewInt(1), uint(size))
				n.Sub(n, mod)
			}
			out[i] = n.String()
		case "bool":
			out[i] = readUint(word(i)).Sign() != 0
		case "address":
			w := word(i)
			out[i] = "0x" + hex.EncodeToString(w[12:])
		case "fixedbytes":
			w := word(i)
			out[i] = "0x" + hex.EncodeToString(w[:size])
		case "bytes", "string":
			off := int(readUint(word(i)).Int64())
			if off+32 > len(raw) {
				out[i] = ""
				continue
			}
			length := int(readUint(raw[off : off+32]).Int64())
			if off+32+length > len(raw) {
				length = len(raw) - off - 32
			}
			data := raw[off+32 : off+32+length]
			if kind == "bytes" {
				out[i] = "0x" + hex.EncodeToString(data)
			} else {
				out[i] = string(data)
			}
		}
	}
	return out, nil
}
