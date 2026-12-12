package eventname

import "testing"

// TestImportTargetRefusesWhatNativeWouldRefuseAndPulsesOwnNames pins the server-side re-check of a
// mapped name (M12-k: "a mapped name that fails EventNameValid is refused server-side").
func TestImportTargetRefusesWhatNativeWouldRefuseAndPulsesOwnNames(t *testing.T) {
	for _, ok := range []string{"signup", "Signup_Form", "outbound_link", "file_download", "404", "a", "x_1",
		"a234567890123456789012345678901234567890123456789012345678901234"} {
		if why := ImportTarget(ok); why != "" {
			t.Errorf("ImportTarget(%q) = %q, want accepted", ok, why)
		}
	}
	for _, bad := range []string{"", " signup", "signup ", "Signup Form", "Outbound Link: Click", "é", "sign-up",
		"a2345678901234567890123456789012345678901234567890123456789012345", // 65
		"pageview", "pulse_click", "pulse_copy", "pulse_form_submit", "pulse_anything",
		"rage_click", "dead_click", "content_copy", "content_print", "video_play", "video_pause", "video_complete",
		"(other)"} {
		if why := ImportTarget(bad); why == "" {
			t.Errorf("ImportTarget(%q) accepted, want refused", bad)
		}
	}
}

// Valid is native ingest's rule, unchanged by the move: empty is valid (the default pageview).
func TestValidIsNativeIngestsRule(t *testing.T) {
	if Valid("") != "" || Valid("signup") != "" || Valid("sign up") == "" || Valid(string(make([]byte, 65))) == "" {
		t.Fatal("Valid changed meaning")
	}
}
