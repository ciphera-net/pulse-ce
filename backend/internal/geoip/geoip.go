package geoip

import (
	"log/slog"
	"net"
	"strings"

	"github.com/oschwald/geoip2-golang"
)

// reader is the package-level MMDB reader (thread-safe for concurrent use).
var reader *geoip2.Reader

// GeoResult holds the results of a GeoIP lookup.
type GeoResult struct {
	// Country is the ISO 3166-1 alpha-2 code, upper case. Pulse Cloud takes a visitor's country from its CDN's header
	// and uses this only when no header names one; a Community Edition server has no CDN in front, so its countries
	// come from here (internal/api getCountry).
	Country string
	City    string
	Region  string
}

// Init opens a GeoIP City database (DB-IP Lite or MaxMind GeoLite2) at the given path.
// If path is empty or the file cannot be opened, it logs and leaves the
// reader nil. Subsequent Lookup calls will return empty results.
func Init(path string) {
	if path == "" {
		slog.Info("geoip: no GEOIP_DB_PATH configured, geo lookups disabled")
		return
	}

	var err error
	reader, err = geoip2.Open(path)
	if err != nil {
		slog.Warn("geoip: failed to open database, geo lookups will be unavailable",
			"path", path, "error", err)
		reader = nil
		return
	}

	slog.Info("geoip: database loaded", "path", path)
}

// Close releases the database resources. Safe to call if reader is nil.
func Close() {
	if reader != nil {
		reader.Close()
	}
}

// Lookup performs a city lookup for the given IP string.
// Returns empty GeoResult if the reader is nil, IP is invalid, or lookup fails.
func Lookup(ipStr string) GeoResult {
	if reader == nil {
		return GeoResult{}
	}

	ip := net.ParseIP(ipStr)
	if ip == nil {
		return GeoResult{}
	}

	record, err := reader.City(ip)
	if err != nil {
		return GeoResult{}
	}

	var result GeoResult
	result.Country = strings.ToUpper(record.Country.IsoCode)
	result.City = CleanCityName(record.City.Names["en"])
	if len(record.Subdivisions) > 0 {
		if name := record.Subdivisions[0].Names["en"]; name != "" {
			result.Region = name
		} else {
			result.Region = record.Subdivisions[0].IsoCode
		}
	}
	return result
}

// CleanCityName strips parenthetical suffixes that some GeoIP databases append,
// e.g. "Islamabad (H 9/1)" → "Islamabad", "Sofia (Old City Center)" → "Sofia".
//
// Exported because it is the ONE definition of a stored city name: Lookup applies it to what
// native ingest stores, BuildPlaceIndex to every city an imported GeoNames id resolves to, and an
// import source that hands Pulse a city NAME rather than an id calls it directly, so the three
// can never disagree on "Sofia" versus "Sofia (Old City Center)" (PULSE-113, M6-a).
func CleanCityName(name string) string {
	if i := strings.Index(name, " ("); i > 0 {
		return name[:i]
	}
	return name
}
