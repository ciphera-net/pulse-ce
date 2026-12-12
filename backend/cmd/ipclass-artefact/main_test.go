package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// artefact builds a syntactically valid artefact with n prefixes, so a test can straddle the size
// floor with something that is otherwise entirely correct — which is the case the floor exists for
// and the case a digest check cannot see.
func artefact(n int) []byte {
	var b strings.Builder
	b.WriteString("# format_rev: 1\n")
	b.WriteString("# built_at: 2026-08-11T00:00:00Z\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "10.%d.%d.0/24\tdatacenter\n", i/256, i%256)
	}
	return []byte(b.String())
}

// store is an object store as a map, which is all the validation chain needs to be exercised.
type store map[string][]byte

func (s store) get(key string) ([]byte, error) {
	v, ok := s[key]
	if !ok {
		return nil, fmt.Errorf("no such key %q", key)
	}
	return v, nil
}

func newStore(body []byte) store {
	key := ArtefactKey(body)
	return store{pointerKey: []byte(key + "\n"), key: body}
}

// TestFetchInstallsAWholeArtefact is the positive half without which every negative case below
// proves nothing: a chain that refuses everything passes all of them.
func TestFetchInstallsAWholeArtefact(t *testing.T) {
	body := artefact(1500)
	out := filepath.Join(t.TempDir(), "prefixes.tsv")

	if err := install(newStore(body).get, out, 1000); err != nil {
		t.Fatalf("a whole, correctly-addressed artefact was refused: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("nothing was installed: %v", err)
	}
	if string(got) != string(body) {
		t.Error("the installed bytes differ from the published bytes")
	}
}

// TestFetchRefusesAndLeavesTheMountUntouched is the property the whole failure-mode decision rests
// on.
//
// The init container deliberately does NOT fail the pod on a fetch error — the server falls back to
// its embedded table and the load-failure metric pages within the hour, whereas failing the pod
// would couple every restart to an object store's availability. That trade is only defensible if a
// bad artefact never reaches the mount path, because a VALID, SMALL table is the one failure
// neither the loader's shrink guard nor the fallback covers: it reclassifies most of the internet
// as `unknown` while `pulse_cerberus_ipclass_entries` reports a number that reads as healthy.
//
// So each case asserts two things: the refusal, and that the destination is still exactly what it
// was. A fetcher that refuses AFTER writing has refused nothing.
func TestFetchRefusesAndLeavesTheMountUntouched(t *testing.T) {
	good := artefact(1500)

	cases := []struct {
		name  string
		store store
		want  string
	}{
		{
			// A transfer that ended early, or was corrupted, or a pointer naming the wrong object:
			// all three land here, and none of them is distinguishable by byte count.
			name: "the body does not match the digest the pointer names",
			store: func() store {
				s := newStore(good)
				s[ArtefactKey(good)] = good[:len(good)/2]
				return s
			}(),
			want: "digest mismatch",
		},
		{
			// Correctly hashed, correctly addressed, and still wrong: the BUILD was truncated, so
			// the object faithfully carries a table that classifies almost nothing.
			name:  "a whole artefact that is itself a truncated build",
			store: newStore(artefact(12)),
			want:  "against a floor of",
		},
		{
			name: "the pointer does not name a content-addressed key",
			store: func() store {
				s := newStore(good)
				s[pointerKey] = []byte("artefacts/prefixes.tsv\n")
				return s
			}(),
			want: "not content-addressed",
		},
		{
			name: "the pointer names a key whose digest is the wrong length",
			store: func() store {
				s := newStore(good)
				s[pointerKey] = []byte("artefacts/sha256-abc123.tsv\n")
				return s
			}(),
			want: "character digest",
		},
		{
			name: "the artefact does not parse under the server's parser",
			store: func() store {
				body := []byte("# format_rev: 1\nthis is not a prefix table\n" + strings.Repeat("nonsense\n", 2000))
				return newStore(body)
			}(),
			want: "",
		},
		{
			name:  "the pointer is absent entirely",
			store: store{},
			want:  "read pointer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "prefixes.tsv")
			const previous = "# format_rev: 1\n192.0.2.0/24\tdatacenter\n"
			if err := os.WriteFile(out, []byte(previous), 0o644); err != nil {
				t.Fatal(err)
			}

			err := install(tc.store.get, out, 1000)
			if err == nil {
				t.Fatal("the artefact was accepted")
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q — it was refused for the wrong reason, "+
					"which means this case is not exercising the guard it names", err, tc.want)
			}

			got, readErr := os.ReadFile(out)
			if readErr != nil {
				t.Fatalf("the destination was destroyed by a REFUSED fetch: %v", readErr)
			}
			if string(got) != previous {
				t.Error("the destination was overwritten by a refused fetch — the pod would boot " +
					"on a partial table, which is the one case the embedded fallback does not cover")
			}

			// No temp files left behind either: a directory that fills with .ipclass-* after a
			// string of failed fetches is a disk that fills on an emptyDir with a size limit.
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".ipclass-") {
					t.Errorf("a temp file survived a refused fetch: %s", e.Name())
				}
			}
		})
	}
}

// TestArtefactKeyRoundTrips pins the writer and the reader to ONE key layout.
//
// They are in one binary precisely so this cannot drift, and this is the assertion that says so:
// the key `publish` writes is the key `fetch` can extract a digest from, and that digest is the
// body's actual hash rather than a hash of something adjacent to it.
func TestArtefactKeyRoundTrips(t *testing.T) {
	body := artefact(50)
	key := ArtefactKey(body)

	if !strings.HasPrefix(key, artefactPrefix) {
		t.Errorf("key %q is not under the artefact prefix; a lifecycle rule written against that "+
			"prefix would not cover it", key)
	}
	if key == pointerKey || strings.HasSuffix(key, "/"+pointerKey) {
		t.Error("an artefact key collided with the pointer key")
	}

	digest, err := HashFromKey(key)
	if err != nil {
		t.Fatalf("the key this binary writes cannot be read back by this binary: %v", err)
	}
	sum := sha256.Sum256(body)
	if digest != hex.EncodeToString(sum[:]) {
		t.Error("the key does not carry the body's own digest, so the integrity check compares " +
			"the body against something other than itself")
	}

	// And a different body gets a different key, or content addressing is not addressing content
	// and a rollback would overwrite the thing it is rolling back from.
	if ArtefactKey(artefact(51)) == key {
		t.Error("two different artefacts share one key")
	}
}

// TestCountEntriesSkipsCommentsAndBlanks keeps the fetcher's floor and the pipeline's per-source
// floors counting the same thing.
//
// They are written in different languages against the same file, and two definitions of "how big is
// this" compared as if they were one is precisely the error that made the ipclass pipeline
// unrunnable in the first place (a blanket `-lt 50` over sources of ~16,700, ~1,094 and 22).
func TestCountEntriesSkipsCommentsAndBlanks(t *testing.T) {
	body := []byte("# format_rev: 1\n\n10.0.0.0/8\tdatacenter\n   \n# a comment\n10.1.0.0/16\tmobile_carrier\n")
	if got := countEntries(body); got != 2 {
		t.Errorf("countEntries = %d, want 2 — comments and blank lines are counted as prefixes, so "+
			"a header-only artefact could clear the floor", got)
	}
}

// The streamed checksum form is refused by Infomaniak's s3api; the artefact client pins the
// classic behaviour so a future SDK default cannot switch it on silently.
func TestClientPinsClassicChecksums(t *testing.T) {
	t.Setenv("IPCLASS_S3_ENDPOINT", "https://s3.example")
	t.Setenv("IPCLASS_S3_REGION", "us-east-1")
	t.Setenv("IPCLASS_S3_BUCKET", "ciphera-cerberus-ipclass")
	t.Setenv("IPCLASS_S3_ACCESS_KEY", "AK")
	t.Setenv("IPCLASS_S3_SECRET_KEY", "SK")
	c, _, err := client(context.Background())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	o := c.Options()
	if o.RequestChecksumCalculation != aws.RequestChecksumCalculationWhenRequired {
		t.Errorf("RequestChecksumCalculation = %v, want WhenRequired", o.RequestChecksumCalculation)
	}
	if o.ResponseChecksumValidation != aws.ResponseChecksumValidationWhenRequired {
		t.Errorf("ResponseChecksumValidation = %v, want WhenRequired", o.ResponseChecksumValidation)
	}
	if o.Region != "us-east-1" {
		t.Errorf("Region = %q, want the configured us-east-1", o.Region)
	}
}
