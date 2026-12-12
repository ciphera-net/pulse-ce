package config

import "testing"

// SEC-7: the session-verification modes and what each must be given.
func TestApplySessionVerification(t *testing.T) {
	const long = "a-pulse-local-secret-of-32+-chars"
	cases := []struct {
		name                          string
		env                           map[string]string
		readKey, idURL, jwt, wantMode string
		wantLocal                     string
		wantErr                       bool
	}{
		{name: "default is local, local secret defaults to JWT_SECRET", env: map[string]string{"JWT_SECRET": "jwt-key"}, jwt: "jwt-key", wantMode: "local", wantLocal: "jwt-key"},
		{name: "local keeps an explicit local secret", env: map[string]string{"JWT_SECRET": "jwt-key", "PULSE_LOCAL_SECRET": long}, jwt: "jwt-key", wantMode: "local", wantLocal: long},
		{name: "local without JWT_SECRET outside development fails", env: map[string]string{}, wantErr: true},
		{name: "introspect with everything it needs", env: map[string]string{"SESSION_VERIFY": "introspect", "PULSE_LOCAL_SECRET": long}, readKey: "k", idURL: "http://id", wantMode: "introspect", wantLocal: long},
		{name: "introspect refuses to start holding JWT_SECRET", env: map[string]string{"SESSION_VERIFY": "introspect", "PULSE_LOCAL_SECRET": long, "JWT_SECRET": "jwt-key"}, readKey: "k", idURL: "http://id", wantErr: true},
		{name: "introspect needs the read-only ID key", env: map[string]string{"SESSION_VERIFY": "introspect", "PULSE_LOCAL_SECRET": long}, idURL: "http://id", wantErr: true},
		{name: "introspect needs its own local secret", env: map[string]string{"SESSION_VERIFY": "introspect"}, readKey: "k", idURL: "http://id", wantErr: true},
		{name: "an unknown mode fails", env: map[string]string{"SESSION_VERIFY": "trust-me", "JWT_SECRET": "jwt-key"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"SESSION_VERIFY", "PULSE_LOCAL_SECRET", "JWT_SECRET"} {
				t.Setenv(k, tc.env[k])
			}
			cfg := &Config{Env: "staging", JWTSecret: tc.jwt, IdentityReadSecret: tc.readKey, CipheraIDURL: tc.idURL}
			err := applySessionVerification(cfg)
			if tc.wantErr {
				if err == nil {
					t.Fatal("want an error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.SessionVerify != tc.wantMode || cfg.LocalSecret != tc.wantLocal {
				t.Errorf("mode=%q local=%q, want %q %q", cfg.SessionVerify, cfg.LocalSecret, tc.wantMode, tc.wantLocal)
			}
			if cfg.SessionVerify == "introspect" && cfg.JWTSecret != "" {
				t.Error("introspect mode left a JWT secret in the config")
			}
		})
	}
}
