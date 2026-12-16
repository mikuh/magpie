package billing

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"unicode/utf8"
)

// DecodeFields accepts one flat JSON object. Require each field exactly once unless
// optional. In particular, null or missing counts must never release a hold,
// and a repeated amount cannot silently replace the first one.
func DecodeFields(w http.ResponseWriter, r *http.Request, fields map[string]any, optional ...string) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if err != nil || !utf8.Valid(body) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok || fields[key] == nil {
			return false
		}
		var raw json.RawMessage
		if dec.Decode(&raw) != nil || string(raw) == "null" || json.Unmarshal(raw, fields[key]) != nil {
			return false
		}
		delete(fields, key)
	}
	for _, name := range optional {
		delete(fields, name)
	}
	end, err := dec.Token()
	return len(fields) == 0 && err == nil && end == json.Delim('}') && dec.Decode(new(any)) == io.EOF
}
