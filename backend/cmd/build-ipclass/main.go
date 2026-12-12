// Command build-ipclass assembles the network-class artefact from EU-sourced inputs.
//
// It runs at BUILD TIME, weekly, outside the request path. That is the whole sovereignty argument
// for this design: no third-party IP-intelligence service is queried when a visitor loads a page —
// a file is read at boot and re-read when it changes. MaxMind, IPinfo, IP2Location and every
// per-request lookup API are rejected. DB-IP's corporate jurisdiction is unverified and it is not
// to be used until somebody checks.
//
// INPUTS ARE FILES, not URLs, and that is deliberate. The fetching belongs in the pipeline where
// it can be pinned, cached, retried and audited; putting it here would put a network call one
// refactor away from the request path, and a comment is not enough to stop that.
//
//	build-ipclass \
//	  -datacenter aws.txt,gcp.txt,azure.txt,cloudflare.txt,hetzner.txt,ovh.txt,scaleway.txt,exoscale.txt \
//	  -mobile carriers.txt \
//	  -residential residential.txt \
//	  -built-at 2026-08-10T00:00:00Z \
//	  -out prefixes.tsv
//
// Each input is a plain list of prefixes, one per line, `#` for comments — the shape every
// provider's published range file reduces to, and the shape a RIPE/RIR extract is trivially
// rendered into.
//
// PRECEDENCE IS APPLIED HERE, ONCE: mobile_carrier beats datacenter beats residential when the
// same prefix appears in more than one input. A mobile ASN with a hosting sub-allocation still
// egresses real humans, and misclassifying them costs exactly the population this system has
// already false-positived. Applying it at build time rather than at lookup time means the answer
// is in the artefact, where it can be diffed and read.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/cerberus/classify"
	"github.com/ciphera/pulse-backend/internal/cerberus/ipclass"
)

func main() {
	var (
		datacenter  = flag.String("datacenter", "", "comma-separated files of datacenter/hosting prefixes")
		mobile      = flag.String("mobile", "", "comma-separated files of mobile-carrier PREFIXES (adopter escape hatch; the pipeline uses -mobile-asn)")
		mobileASN   = flag.String("mobile-asn", "", "file of mobile-carrier ASNs (`AS1234  CC  Operator`), resolved through -asn-prefixes")
		asnPrefixes = flag.String("asn-prefixes", "", "prefix<TAB>asn map from RIR delegated-extended statistics, used to resolve -mobile-asn")
		residential = flag.String("residential", "", "comma-separated files of residential prefixes")
		hostingASN  = flag.String("datacenter-asn", "", "file of hosting ASNs, one `AS1234` per line (anything after it ignored), resolved through -asn-prefixes into the datacenter class")
		skipASN     = flag.String("datacenter-asn-skip", "", "file of ASNs never resolved into the datacenter class, one `AS1234` per line: networks that carry real people (a consumer VPN such as Cloudflare WARP)")
		exclude     = flag.String("exclude", "", "comma-separated files of prefixes or addresses (the first comma-separated field of each line) removed from the datacenter class: iCloud Private Relay, consumer VPN exits, Tor exits")
		out         = flag.String("out", "prefixes.tsv", "artefact to write")
		builtAt     = flag.String("built-at", "", "RFC3339 build timestamp (default: now)")
		minEntries  = flag.Int("min-entries", 1000, "refuse to write an artefact smaller than this")
	)
	flag.Parse()

	stamp := time.Now().UTC()
	if *builtAt != "" {
		t, err := time.Parse(time.RFC3339, *builtAt)
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid -built-at: %v\n", err)
			os.Exit(1)
		}
		stamp = t.UTC()
	}

	// * Lowest precedence first, so a later class overwrites an earlier one for the same prefix.
	// * The order below IS the precedence rule, written once.
	classed := map[netip.Prefix]classify.ASNClass{}

	// * Carrier prefixes are RESOLVED FROM ASNs, never typed. An ASN is an identity that can be
	// * checked against the registry; a prefix written by hand is an unverified number that looks
	// * like a measurement, and this file used to contain 14 of them.
	var carrierPrefixes []netip.Prefix
	if *mobileASN != "" {
		if *asnPrefixes == "" {
			fmt.Fprintln(os.Stderr, "-mobile-asn needs -asn-prefixes: the ASNs are an operator list, and something has to say which prefixes each operator holds")
			os.Exit(1)
		}
		asns, err := loadASNs(*mobileASN)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", *mobileASN, err)
			os.Exit(1)
		}
		carrierPrefixes, err = resolveASNs(*asnPrefixes, asns)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", *asnPrefixes, err)
			os.Exit(1)
		}
		// * An operator that resolves to NOTHING is a typo in an ASN or a stale registry extract,
		// * and either way it silently removes protection for that operator's users. Named, not
		// * counted: "42 of 47 resolved" is a number nobody acts on.
		unresolved := unresolvedASNs(*asnPrefixes, asns)
		for _, a := range unresolved {
			fmt.Fprintf(os.Stderr, "⚠️  %s resolved to no prefixes — check the ASN or the registry extract\n", a)
		}
		fmt.Fprintf(os.Stderr, "%-40s %8d prefixes -> mobile_carrier (from %d ASNs, %d unresolved)\n",
			*mobileASN, len(carrierPrefixes), len(asns), len(unresolved))
	}
	// * The datacenter class is built as a set of its own and written in only after the exclusions and
	// * the carriers have been cut out of it (hostingPrefixes), so no person-carrying address is ever
	// * inside a datacenter prefix, whichever reader looks (the bot filter reads the datacenter lines
	// * alone, with no longest-prefix rule to rescue a carrier sub-range).
	var hosting []netip.Prefix
	for _, path := range split(*datacenter) {
		ps, err := loadList(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			os.Exit(1)
		}
		hosting = append(hosting, ps...)
		fmt.Fprintf(os.Stderr, "%-40s %8d prefixes -> datacenter\n", path, len(ps))
	}
	if *hostingASN != "" {
		if *asnPrefixes == "" {
			fmt.Fprintln(os.Stderr, "-datacenter-asn needs -asn-prefixes")
			os.Exit(1)
		}
		asns, err := loadASNNumbers(*hostingASN)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", *hostingASN, err)
			os.Exit(1)
		}
		skipped := 0
		if *skipASN != "" {
			skip, err := loadASNNumbers(*skipASN)
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", *skipASN, err)
				os.Exit(1)
			}
			drop := map[uint32]bool{}
			for _, a := range skip {
				drop[a.num] = true
			}
			kept := asns[:0]
			for _, a := range asns {
				if drop[a.num] {
					skipped++
					continue
				}
				kept = append(kept, a)
			}
			asns = kept
		}
		ps, err := resolveASNs(*asnPrefixes, asns)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", *asnPrefixes, err)
			os.Exit(1)
		}
		hosting = append(hosting, ps...)
		fmt.Fprintf(os.Stderr, "%-40s %8d prefixes -> datacenter (from %d ASNs, %d skipped)\n", *hostingASN, len(ps), len(asns), skipped)
	}
	var cut []netip.Prefix
	for _, path := range split(*exclude) {
		ps, err := loadList(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			os.Exit(1)
		}
		cut = append(cut, ps...)
		fmt.Fprintf(os.Stderr, "%-40s %8d prefixes cut from datacenter\n", path, len(ps))
	}
	// * Carriers are cut out too, from the ASN list and from -mobile prefix files: a mobile ASN with a
	// * hosting sub-allocation still egresses real people.
	var mobileFiles []netip.Prefix
	for _, path := range split(*mobile) {
		ps, err := loadList(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			os.Exit(1)
		}
		mobileFiles = append(mobileFiles, ps...)
		fmt.Fprintf(os.Stderr, "%-40s %8d prefixes -> mobile_carrier\n", path, len(ps))
	}
	carved := hostingPrefixes(hosting, append(append(cut, carrierPrefixes...), mobileFiles...))
	fmt.Fprintf(os.Stderr, "%-40s %8d prefixes (datacenter, after the cuts)\n", "", len(carved))

	for _, spec := range []struct {
		files string
		class classify.ASNClass
	}{
		{*residential, classify.ASNResidential},
	} {
		for _, path := range split(spec.files) {
			n, err := load(path, spec.class, classed)
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
				os.Exit(1)
			}
			fmt.Fprintf(os.Stderr, "%-40s %8d prefixes -> %s\n", path, n, spec.class)
		}
	}

	for _, p := range carved {
		classed[p.Masked()] = classify.ASNDatacenter
	}
	// * Applied LAST so carrier wins over datacenter for the same prefix, which is the precedence
	// * rule: a mobile ASN with a hosting sub-allocation still egresses real humans.
	for _, p := range append(mobileFiles, carrierPrefixes...) {
		classed[p.Masked()] = classify.ASNMobileCarrier
	}

	if len(classed) < *minEntries {
		// * A partial fetch produces a valid, small artefact, and the loader would install it if
		// * the shrink guard did not catch it. Refusing to WRITE one is cheaper than refusing to
		// * load it, and it fails the pipeline where somebody is watching rather than a pod at
		// * 3am.
		fmt.Fprintf(os.Stderr, "REFUSING: %d prefixes is below the -min-entries floor of %d.\n", len(classed), *minEntries)
		fmt.Fprintln(os.Stderr, "A truncated input produces a perfectly valid artefact that reclassifies most of")
		fmt.Fprintln(os.Stderr, "the internet as `unknown`. Check the fetch step before lowering this.")
		os.Exit(1)
	}

	prefixes := make([]netip.Prefix, 0, len(classed))
	for p := range classed {
		prefixes = append(prefixes, p)
	}
	// * Sorted output, so two builds of the same inputs produce byte-identical files and a real
	// * change is visible in a diff rather than buried in reordering.
	sort.Slice(prefixes, func(i, j int) bool {
		a, b := prefixes[i], prefixes[j]
		if a.Addr().Is4() != b.Addr().Is4() {
			return a.Addr().Is4()
		}
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c < 0
		}
		return a.Bits() < b.Bits()
	})

	var sb strings.Builder
	fmt.Fprintf(&sb, "# Cerberus network-class artefact.\n#\n")
	fmt.Fprintf(&sb, "# Built at build time from EU-sourced inputs. No IP-intelligence service is queried in\n")
	fmt.Fprintf(&sb, "# the request path; this file is read at boot and re-read when it changes.\n#\n")
	fmt.Fprintf(&sb, "# Precedence, applied here rather than at lookup: mobile_carrier > datacenter >\n")
	fmt.Fprintf(&sb, "# residential. A mobile ASN with a hosting sub-allocation still egresses real people.\n#\n")
	if *hostingASN != "" {
		// * The hosting ASN list's licence asks for this credit wherever its data is redistributed.
		fmt.Fprintf(&sb, "# Hosting networks include X4BNet lists_vpn (https://github.com/X4BNet/lists_vpn), whose data\n")
		fmt.Fprintf(&sb, "# derives in part from IPLocate.io, licensed CC BY-SA 4.0.\n#\n")
	}
	fmt.Fprintf(&sb, "# format_rev: %d\n# built_at: %s\n", ipclass.FormatRev, stamp.Format(time.RFC3339))
	for _, p := range prefixes {
		fmt.Fprintf(&sb, "%s\t%s\n", p, classed[p])
	}

	// * Parse what was just produced, before writing it. An artefact that the loader would reject
	// * must not reach a registry, because the failure would then surface at boot in production
	// * instead of in the pipeline that made it.
	if _, err := ipclass.Parse(strings.NewReader(sb.String())); err != nil {
		fmt.Fprintf(os.Stderr, "the generated artefact does not load: %v\n", err)
		os.Exit(1)
	}

	if err := os.WriteFile(*out, []byte(sb.String()), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", *out, err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "\nwrote %s: %d prefixes, built_at %s\n", *out, len(prefixes), stamp.Format(time.RFC3339))
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func load(path string, class classify.ASNClass, into map[netip.Prefix]classify.ASNClass) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	n, line := 0, 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		// * A bare address is accepted as a host route. Some published lists mix the two, and
		// * dropping those lines silently would shrink the artefact for a reason nobody could see.
		if !strings.Contains(text, "/") {
			addr, err := netip.ParseAddr(text)
			if err != nil {
				return n, fmt.Errorf("line %d: %q is neither a prefix nor an address", line, text)
			}
			text = fmt.Sprintf("%s/%d", addr, addr.BitLen())
		}
		p, err := netip.ParsePrefix(text)
		if err != nil {
			return n, fmt.Errorf("line %d: %w", line, err)
		}
		into[p.Masked()] = class
		n++
	}
	return n, sc.Err()
}

// loadList reads a list of prefixes or addresses, one per line; for a CSV line (iCloud Private Relay's
// egress-ip-ranges.csv) the first field. A bare address is a host route.
func loadList(path string) ([]netip.Prefix, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []netip.Prefix
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		text, _, _ = strings.Cut(text, ",")
		text = strings.TrimSpace(text)
		if !strings.Contains(text, "/") {
			addr, err := netip.ParseAddr(text)
			if err != nil {
				return nil, fmt.Errorf("line %d: %q is neither a prefix nor an address", line, text)
			}
			text = fmt.Sprintf("%s/%d", addr, addr.BitLen())
		}
		p, err := netip.ParsePrefix(text)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		out = append(out, p.Masked())
	}
	return out, sc.Err()
}

// loadASNNumbers reads `AS1234` at the start of each line and ignores the rest (X4BNet's
// input/datacenter/ASN.txt carries a comment after each number). A line `-AS1234` is that list's way
// of REMOVING a network (a residential ISP someone reported); those come back in negated, and are
// never resolved into the datacenter class.
func loadASNNumbers(path string) ([]asnEntry, error) {
	all, negated, err := loadASNList(path)
	if err != nil {
		return nil, err
	}
	drop := map[uint32]bool{}
	for _, a := range negated {
		drop[a.num] = true
	}
	var out []asnEntry
	for _, a := range all {
		if !drop[a.num] {
			out = append(out, a)
		}
	}
	return out, nil
}

func loadASNList(path string) (include, negated []asnEntry, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		field := strings.Fields(text)[0]
		neg := strings.HasPrefix(field, "-")
		n, err := strconv.ParseUint(strings.TrimPrefix(strings.ToUpper(strings.TrimPrefix(field, "-")), "AS"), 10, 32)
		if err != nil {
			return nil, nil, fmt.Errorf("line %d: %q is not an AS number", line, field)
		}
		if neg {
			negated = append(negated, asnEntry{num: uint32(n)})
		} else {
			include = append(include, asnEntry{num: uint32(n)})
		}
	}
	return include, negated, sc.Err()
}

// asnEntry is one line of the curated operator list.
type asnEntry struct {
	num     uint32
	country string
	name    string
}

func (a asnEntry) String() string { return fmt.Sprintf("AS%d (%s %s)", a.num, a.country, a.name) }

// loadASNs reads `AS1234  CC  Operator name` lines.
func loadASNs(path string) ([]asnEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []asnEntry
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fields := strings.Fields(text)
		if len(fields) < 2 {
			return nil, fmt.Errorf("line %d: expected `AS<number>  <CC>  <operator>`, got %q", line, text)
		}
		numStr := strings.TrimPrefix(strings.ToUpper(fields[0]), "AS")
		n, err := strconv.ParseUint(numStr, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("line %d: %q is not an AS number", line, fields[0])
		}
		out = append(out, asnEntry{num: uint32(n), country: fields[1], name: strings.Join(fields[2:], " ")})
	}
	return out, sc.Err()
}

// resolveASNs turns the operator list into prefixes using a `prefix<TAB>asn` map.
func resolveASNs(mapPath string, asns []asnEntry) ([]netip.Prefix, error) {
	want := map[uint32]bool{}
	for _, a := range asns {
		want[a.num] = true
	}
	f, err := os.Open(mapPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []netip.Prefix
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fields := strings.Fields(text)
		if len(fields) != 2 {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimPrefix(strings.ToUpper(fields[1]), "AS"), 10, 32)
		if err != nil || !want[uint32(n)] {
			continue
		}
		p, err := netip.ParsePrefix(fields[0])
		if err != nil {
			continue
		}
		out = append(out, p)
	}
	return out, sc.Err()
}

// unresolvedASNs names the operators the registry extract knows nothing about.
//
// It is a separate pass rather than a counter because the useful output is the OPERATOR NAME: an
// ASN that resolves to nothing has either been mistyped or has changed hands, and in both cases
// that operator's users silently lose their protective conjunct. "42 of 47 resolved" is a number
// nobody acts on.
func unresolvedASNs(mapPath string, asns []asnEntry) []string {
	seen := map[uint32]bool{}
	f, err := os.Open(mapPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		fields := strings.Fields(strings.TrimSpace(sc.Text()))
		if len(fields) != 2 {
			continue
		}
		if n, err := strconv.ParseUint(strings.TrimPrefix(strings.ToUpper(fields[1]), "AS"), 10, 32); err == nil {
			seen[uint32(n)] = true
		}
	}
	var out []string
	for _, a := range asns {
		if !seen[a.num] {
			out = append(out, a.String())
		}
	}
	sort.Strings(out)
	return out
}
