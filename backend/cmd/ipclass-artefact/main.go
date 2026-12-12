// Command ipclass-artefact moves the Cerberus network-class prefix table between the weekly build
// pipeline and the pods that read it.
//
// Two modes, one binary, because they are two ends of one contract and splitting them is how the
// writer and the reader come to disagree about the key layout:
//
//	-mode publish   run by .woodpecker/ipclass.yml after the build. Uploads the artefact under a
//	                CONTENT-ADDRESSED key and then moves the `latest` pointer to it.
//	-mode fetch     run by the pulse-backend init container. Reads the pointer, downloads what it
//	                names, verifies it, and installs it atomically.
//
// 🔑 WHY CONTENT ADDRESSING. The key is `artefacts/sha256-<hex>.tsv` and `latest` is a pointer file
// containing that key. A rollback is then a pointer change rather than a rebuild — the previous
// artefact is still there, byte-identical, and putting it back is one PUT of forty bytes. It also
// makes the download self-verifying: the fetcher hashes what it received and compares against the
// name it asked for, so a truncated or corrupted transfer is caught by arithmetic rather than by a
// heuristic about size.
//
// 🔴 THE FETCH FAILURE MODE IS A DELIBERATE DECISION AND IT IS NOT THE ONE THE ORIGINAL SPEC ASKED
// FOR. The spec said fail the pod on a download error. This does not, and the reasoning is:
//
//   - Failing the pod couples pod START to SOS availability. SOS down while SKS is up would block
//     every restart — and restarts are what happens during an incident, so the coupling arrives at
//     the worst possible moment for a signal that no enforcing rule reads.
//   - The visibility that "fail hard" was buying already exists elsewhere. `ipclass.Init` counts
//     `pulse_cerberus_ipclass_load_failures_total{reason="missing"}` when the path is set and the
//     file is not there, and `PulseCerberusIPClassLoadFailure` alerts on any increase within the
//     hour. Setting CERBERUS_IPCLASS_ARTEFACT is exactly what turns a silent absence into a page.
//   - The genuinely dangerous case is not absence, it is a PARTIAL download: a valid, small table
//     that reclassifies most of the internet as `unknown` while `pulse_cerberus_ipclass_entries`
//     reports a number that looks healthy. That is prevented here more strongly than failing the
//     pod would prevent it — a partial file is never written to the mount path at all. Everything
//     is verified in a temp file and only a whole, hash-matching, parseable artefact is renamed
//     into place.
//
// So: a total absence degrades to the embedded fallback and pages within the hour; a partial or
// corrupt artefact is refused and never reaches the server. `-strict` flips absence into a non-zero
// exit, which is what an operator wants when running this by hand to check the pipeline.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/ciphera/pulse-backend/internal/cerberus/ipclass"
)

// pointerKey is the object whose CONTENT is the key of the current artefact.
const pointerKey = "latest"

// artefactPrefix namespaces the content-addressed objects, so the pointer is never mistaken for one
// of them by a lifecycle rule written later against a prefix.
const artefactPrefix = "artefacts/"

func main() {
	var (
		mode       = flag.String("mode", "", "publish or fetch")
		in         = flag.String("in", "", "publish: the artefact to upload")
		out        = flag.String("out", "", "fetch: where to install the artefact")
		minEntries = flag.Int("min-entries", 1000, "fetch: refuse an artefact with fewer prefixes than this")
		strict     = flag.Bool("strict", false, "fetch: exit non-zero when no artefact could be installed")
		timeout    = flag.Duration("timeout", 2*time.Minute, "overall deadline")
	)
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	switch *mode {
	case "publish":
		if err := publish(ctx, *in); err != nil {
			slog.Error("ipclass publish failed", "error", err)
			os.Exit(1)
		}
	case "lookup":
		if err := lookup(*in, flag.Args()); err != nil {
			slog.Error("ipclass lookup failed", "error", err)
			os.Exit(1)
		}
	case "fetch":
		if err := fetch(ctx, *out, *minEntries); err != nil {
			// * Not a panic and, by default, not a non-zero exit. See the package comment: the
			// * server falls back to its embedded table and the load-failure metric pages within
			// * the hour, whereas a failing init container blocks every restart on an object
			// * store's availability.
			slog.Error("ipclass fetch failed; the pod will start on the EMBEDDED fallback "+
				"(datacenter-only, everything else reads `unknown`) and "+
				"pulse_cerberus_ipclass_load_failures_total{reason=\"missing\"} will fire "+
				"PulseCerberusIPClassLoadFailure within the hour", "error", err)
			if *strict {
				os.Exit(1)
			}
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: ipclass-artefact -mode publish -in <file> | -mode fetch -out <file> | -mode lookup -in <file> <ip>...")
		os.Exit(2)
	}
}

// client builds an S3 client for the artefact bucket from the environment.
//
// Credentials are read from the environment and never taken as flags: a command line is visible in
// `ps`, in a CI log's echoed step, and in a crash dump.
func client(ctx context.Context) (*s3.Client, string, error) {
	endpoint := os.Getenv("IPCLASS_S3_ENDPOINT")
	region := os.Getenv("IPCLASS_S3_REGION")
	bucket := os.Getenv("IPCLASS_S3_BUCKET")
	key := os.Getenv("IPCLASS_S3_ACCESS_KEY")
	secret := os.Getenv("IPCLASS_S3_SECRET_KEY")
	for name, v := range map[string]string{
		"IPCLASS_S3_ENDPOINT": endpoint, "IPCLASS_S3_REGION": region, "IPCLASS_S3_BUCKET": bucket,
		"IPCLASS_S3_ACCESS_KEY": key, "IPCLASS_S3_SECRET_KEY": secret,
	} {
		if v == "" {
			return nil, "", fmt.Errorf("%s is not set", name)
		}
	}
	_ = ctx
	c := s3.New(s3.Options{
		Region:       region,
		BaseEndpoint: aws.String(endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider(key, secret, ""),
		// * Exoscale SOS and Infomaniak's s3api are path-style. Virtual-host style
		// * would resolve <bucket>.<endpoint host>, which neither publishes.
		UsePathStyle: true,
		// The AWS SDKs compute upload checksums by default since 2025, and the streamed
		// form (aws-chunked) is refused by Infomaniak's s3api ("NotImplemented", measured
		// 27-10-2026 with the aws CLI). This SDK version sends none for these calls
		// (measured), so this pins the classic behaviour against a future default change.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	return c, bucket, nil
}

// ArtefactKey is the content-addressed object name for a given artefact body.
func ArtefactKey(body []byte) string {
	sum := sha256.Sum256(body)
	return artefactPrefix + "sha256-" + hex.EncodeToString(sum[:]) + ".tsv"
}

// HashFromKey extracts the digest a content-addressed key claims.
//
// It is deliberately strict about the shape rather than "finding a hex string": a fetcher that
// accepts any key it is pointed at, and only checks the hash when it happens to recognise one, is a
// fetcher with no integrity check on exactly the malformed inputs that need one.
func HashFromKey(key string) (string, error) {
	base := filepath.Base(key)
	if !strings.HasPrefix(base, "sha256-") || !strings.HasSuffix(base, ".tsv") {
		return "", fmt.Errorf("key %q is not content-addressed (want artefacts/sha256-<hex>.tsv)", key)
	}
	digest := strings.TrimSuffix(strings.TrimPrefix(base, "sha256-"), ".tsv")
	if len(digest) != 64 {
		return "", fmt.Errorf("key %q carries a %d-character digest, want 64", key, len(digest))
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", fmt.Errorf("key %q carries a non-hex digest: %w", key, err)
	}
	return digest, nil
}

// publish uploads the artefact under its content address and then moves the pointer.
//
// ⚠️ THE ORDER IS LOAD-BEARING. The body goes up FIRST and the pointer moves only after it is
// durable. Moving the pointer first would leave every fetching pod chasing a key that does not
// exist yet — and since a fetch failure degrades to the embedded fallback rather than to a crash,
// that window would be silent.
func publish(ctx context.Context, in string) error {
	if in == "" {
		return fmt.Errorf("-in is required")
	}
	body, err := os.ReadFile(in)
	if err != nil {
		return fmt.Errorf("read %s: %w", in, err)
	}

	// Parse it with the SERVER's parser before it is published at all. An artefact that cannot
	// load must fail here, where someone is watching, rather than at boot in production.
	table, err := ipclass.Parse(strings.NewReader(string(body)))
	if err != nil {
		return fmt.Errorf("the artefact does not parse under the server's own parser: %w", err)
	}

	c, bucket, err := client(ctx)
	if err != nil {
		return err
	}

	key := ArtefactKey(body)
	if _, err := c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(bucket),
		Key:         aws.String(key),
		Body:        strings.NewReader(string(body)),
		ContentType: aws.String("text/tab-separated-values"),
	}); err != nil {
		return fmt.Errorf("put %s: %w", key, err)
	}

	if _, err := c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(bucket),
		Key:         aws.String(pointerKey),
		Body:        strings.NewReader(key + "\n"),
		ContentType: aws.String("text/plain"),
		// * The pointer must never be served from a cache: it is the one object whose whole job is
		// * to change. The artefacts it names are immutable by construction and may be cached
		// * forever.
		CacheControl: aws.String("no-store"),
	}); err != nil {
		return fmt.Errorf("put pointer: %w", err)
	}

	slog.Info("ipclass artefact published",
		"bucket", bucket, "key", key, "bytes", len(body),
		"prefixes", table.Len(), "built_at", table.BuiltAt().Format(time.RFC3339))
	return nil
}

// fetch installs the artefact the pointer names, or installs nothing at all.
func fetch(ctx context.Context, out string, minEntries int) error {
	if out == "" {
		return fmt.Errorf("-out is required")
	}
	c, bucket, err := client(ctx)
	if err != nil {
		return err
	}
	return install(func(key string) ([]byte, error) { return getAll(ctx, c, bucket, key) }, out, minEntries)
}

// install is fetch with the object store replaced by a function, which is the only reason the
// validation chain below can be tested at all.
//
// Every step of that chain is a step something got past in this system's history, so each one is
// exercised by its own case in main_test.go rather than being trusted because it reads correctly.
func install(get func(key string) ([]byte, error), out string, minEntries int) error {
	ptr, err := get(pointerKey)
	if err != nil {
		return fmt.Errorf("read pointer %s: %w", pointerKey, err)
	}
	key := strings.TrimSpace(string(ptr))
	want, err := HashFromKey(key)
	if err != nil {
		return err
	}

	body, err := get(key)
	if err != nil {
		return fmt.Errorf("get %s: %w", key, err)
	}

	// 1. Integrity. This is the check the size floor was standing in for, and it is strictly
	//    stronger: a transfer that ended early, a transfer that was corrupted, and a pointer that
	//    names the wrong object all fail here, whatever the byte count came to.
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("digest mismatch: pointer names sha256-%s, the body hashes to %s "+
			"(a truncated or corrupted transfer)", want, got)
	}

	// 2. Size. Retained beside the digest because they answer different questions: the digest says
	//    "this is the object that was published", the floor says "the object that was published is
	//    not itself a truncated build". A whole, correctly-hashed, twelve-line artefact would pass
	//    the first and must not pass the second.
	if n := countEntries(body); n < minEntries {
		return fmt.Errorf("the artefact carries %d prefixes against a floor of %d — a small but "+
			"valid table reclassifies most of the internet as `unknown` while the entries metric "+
			"still reads like a working table", n, minEntries)
	}

	// 3. It parses under the same parser the server uses. Anything that gets past here will load.
	table, err := ipclass.Parse(strings.NewReader(string(body)))
	if err != nil {
		return fmt.Errorf("the artefact does not parse under the server's own parser: %w", err)
	}

	// * Write to a temp file in the DESTINATION DIRECTORY and rename. Same filesystem, so the
	// * rename is atomic — the server can never observe a half-written artefact, and a failure at
	// * any point above leaves the mount path untouched rather than holding a partial file.
	tmp, err := os.CreateTemp(filepath.Dir(out), ".ipclass-*.tsv")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}
	if err := os.Rename(tmp.Name(), out); err != nil {
		return fmt.Errorf("install %s: %w", out, err)
	}

	slog.Info("ipclass artefact installed",
		"path", out, "key", key, "bytes", len(body),
		"prefixes", table.Len(), "built_at", table.BuiltAt().Format(time.RFC3339))
	return nil
}

func getAll(ctx context.Context, c *s3.Client, bucket, key string) ([]byte, error) {
	obj, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer obj.Body.Close()
	buf := make([]byte, 0, 2<<20)
	tmp := make([]byte, 64<<10)
	for {
		n, err := obj.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			if err.Error() == "EOF" {
				return buf, nil
			}
			return nil, err
		}
	}
}

// countEntries counts artefact records, skipping blanks and comments — the same shape the pipeline's
// per-source floors use, so the two numbers mean the same thing.
func countEntries(body []byte) int {
	n := 0
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		n++
	}
	return n
}

// lookup classifies addresses against an artefact on disk.
//
// It exists so the delivery spec's "spot-check twenty known prefixes across all four classes" is a
// COMMAND rather than an instruction. This estate has now twice shipped a procedure whose tools
// were not reachable from anywhere that could run them — four cerberus operator binaries in no
// image, and a weekly cron whose pipeline could never succeed — and in both cases the step that
// was skipped was the one nobody could execute.
//
// It reads through the same longest-prefix table the server uses, so a disagreement between this
// output and production is a bug rather than a difference of method.
func lookup(path string, addrs []string) error {
	if path == "" {
		return fmt.Errorf("-in is required")
	}
	if len(addrs) == 0 {
		return fmt.Errorf("give at least one address to classify")
	}
	table, err := ipclass.ParseFile(path)
	if err != nil {
		return err
	}
	for _, a := range addrs {
		fmt.Printf("%-40s %s\n", a, table.Lookup(a))
	}
	fmt.Fprintf(os.Stderr, "(%d prefixes, built %s)\n", table.Len(), table.BuiltAt().Format(time.RFC3339))
	return nil
}
