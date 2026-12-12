package upload

import (
	"encoding/json"
	"errors"
	"io"
)

// DecodeStrict decodes one JSON value from r into v, refusing any field v does not declare
// (DisallowUnknownFields: a batch cannot smuggle a raw row's fields past the allowlist, M2-q) and
// anything after the value. The reader's own error — the global 1 MiB body cap's *http.MaxBytesError
// — is returned as it is, for the route to answer 413.
func DecodeStrict(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("unexpected data after the JSON body")
	}
	return nil
}
