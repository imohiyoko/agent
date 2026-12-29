package mcpgw

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
)

// errAmbiguous is returned for JSON that different parsers could read
// differently: an object with the same key twice, also when the keys differ
// only in case (encoding/json matches struct fields case-insensitively, so
// {"method":"tools/call","Method":"ping"} would be checked as ping and run
// as tools/call by a server that keeps the first key). "Differ only in case"
// means Unicode simple folding, as in encoding/json: U+017F folds to "s".
var errAmbiguous = errors.New("duplicate or case-colliding object keys")

// decodeStrict decodes one JSON-RPC message, refusing ambiguous JSON. Only the
// exact field names are read, so a key like "Method" is never taken for
// "method"; other keys are dropped when the message is sent on.
func decodeStrict(b []byte, m *message) error {
	if err := checkKeys(json.NewDecoder(bytes.NewReader(b))); err != nil {
		return err
	}
	return decodeExact(b, m)
}

// decodeExact decodes one JSON-RPC message by its exact field names.
func decodeExact(b []byte, m *message) error {
	var f map[string]json.RawMessage
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	if f == nil { // the body was null
		return errors.New("not an object")
	}
	*m = message{ID: f["id"], Params: f["params"], Result: f["result"], Error: f["error"]}
	for k, dst := range map[string]*string{"jsonrpc": &m.JSONRPC, "method": &m.Method} {
		if v, ok := f[k]; ok {
			if err := json.Unmarshal(v, dst); err != nil {
				return err
			}
		}
	}
	return nil
}

// foldKey maps keys that encoding/json treats as the same field name to the
// same string: each rune becomes the smallest one it folds to.
func foldKey(k string) string {
	return strings.Map(func(r rune) rune {
		for {
			n := unicode.SimpleFold(r)
			if n <= r {
				return n
			}
			r = n
		}
	}, k)
}

func checkKeys(dec *json.Decoder) error {
	dec.UseNumber()
	if err := checkValue(dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

func checkValue(dec *json.Decoder, depth int) error {
	if depth > 64 {
		return errors.New("too deeply nested")
	}
	t, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return err
			}
			k := foldKey(kt.(string))
			if seen[k] {
				return errAmbiguous
			}
			seen[k] = true
			if err := checkValue(dec, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := checkValue(dec, depth+1); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token() // closing delimiter
	return err
}
