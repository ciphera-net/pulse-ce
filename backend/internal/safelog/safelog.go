// Package safelog provides a logging wrapper that scrubs known PII patterns
// from output before they reach stdout. Defense-in-depth against accidental
// PII logging — services should still avoid logging PII, but this is a safety net.
package safelog

import (
	"fmt"
	"log"
	"regexp"
)

var (
	emailRegex = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)
	ipv4Regex  = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	ipv6Regex  = regexp.MustCompile(`\b(?:[0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4}\b`)
	jwtRegex   = regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]+\.eyJ[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+\b`)
)

// Scrub replaces known PII patterns in the input string with redaction markers.
func Scrub(s string) string {
	s = emailRegex.ReplaceAllString(s, "[REDACTED_EMAIL]")
	s = jwtRegex.ReplaceAllString(s, "[REDACTED_JWT]")
	s = ipv6Regex.ReplaceAllString(s, "[REDACTED_IP]")
	s = ipv4Regex.ReplaceAllString(s, "[REDACTED_IP]")
	return s
}

// Printf logs a formatted message after scrubbing PII patterns.
// Drop-in replacement for log.Printf.
func Printf(format string, args ...interface{}) {
	log.Print(Scrub(fmt.Sprintf(format, args...)))
}

// Println logs args after scrubbing PII patterns.
func Println(args ...interface{}) {
	log.Print(Scrub(fmt.Sprint(args...)))
}
