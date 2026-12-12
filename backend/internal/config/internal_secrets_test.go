package config

import (
	"strings"
	"testing"
)

func TestValidateInternalSecrets(t *testing.T) {
	long := func(c string) string { return strings.Repeat(c, 40) }
	cases := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{"none set", Config{}, ""},
		{"both distinct", Config{InternalSecretWarden: long("w"), InternalSecretID: long("i")}, ""},
		{"short warden key", Config{InternalSecretWarden: "short"}, "INTERNAL_SECRET_WARDEN must be at least 32"},
		{"short id key", Config{InternalSecretID: "short"}, "INTERNAL_SECRET_ID must be at least 32"},
		{"warden key equal to id key", Config{InternalSecretWarden: long("k"), InternalSecretID: long("k")}, "must differ: each opens"},
		{"all three distinct", Config{InternalSecretWarden: long("w"), InternalSecretID: long("i"), InternalSecretDittofeed: long("d")}, ""},
		{"short dittofeed key", Config{InternalSecretDittofeed: "short"}, "INTERNAL_SECRET_DITTOFEED must be at least 32"},
		{"dittofeed key equal to warden key", Config{InternalSecretWarden: long("k"), InternalSecretDittofeed: long("k")}, "INTERNAL_SECRET_WARDEN and INTERNAL_SECRET_DITTOFEED must differ"},
		{"dittofeed key equal to id key", Config{InternalSecretID: long("k"), InternalSecretDittofeed: long("k")}, "INTERNAL_SECRET_ID and INTERNAL_SECRET_DITTOFEED must differ"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			err := validateInternalSecrets(&cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidateIdentityHashSecret(t *testing.T) {
	long := func(c string) string { return strings.Repeat(c, 40) }
	cases := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{"unset is allowed", Config{Env: "production"}, ""},
		{"distinct and long", Config{IdentityHashSecret: long("h"), JWTSecret: long("j"), LocalSecret: long("j")}, ""},
		{"short", Config{IdentityHashSecret: "short"}, "at least 32"},
		{"equal to JWT_SECRET", Config{IdentityHashSecret: long("j"), JWTSecret: long("j")}, "must differ"},
		{"equal to PULSE_LOCAL_SECRET", Config{IdentityHashSecret: long("l"), LocalSecret: long("l")}, "must differ"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			err := validateIdentityHashSecret(&cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}
