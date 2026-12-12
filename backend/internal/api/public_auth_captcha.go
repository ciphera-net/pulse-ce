//go:build !community

package api

import "github.com/ciphera/captcha/pkg/client"

// NewCaptchaShareChallenge is Cloud's share-link challenge (public_auth.go): a captcha token, or a solved captcha,
// bound to the action "pulse_public_site", which captcha-backend enforces (signup hardening plan, captcha-backend
// commit 6021258).
func NewCaptchaShareChallenge(captchaClient *client.Client) ShareChallenge {
	return captchaShareChallenge{client: captchaClient}
}

type captchaShareChallenge struct{ client *client.Client }

func (s captchaShareChallenge) Passed(req PublicAuthRequest) bool {
	if req.CaptchaToken != "" {
		result, err := s.client.Validate(req.CaptchaToken, "pulse_public_site", "", "")
		return err == nil && result != nil && result.Valid
	}
	if req.CaptchaID != "" && req.CaptchaSolution != "" {
		_, err := s.client.Verify(req.CaptchaID, req.CaptchaSolution, "pulse_public_site")
		return err == nil
	}
	return false
}
