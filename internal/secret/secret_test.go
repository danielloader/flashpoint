package secret

import "testing"

func TestName(t *testing.T) {
	for _, n := range []string{"Authorization", "Proxy-Authorization", "Set-Cookie", "X-Api-Key", "api_key", "apikey", "X-Auth-Token", "X-Csrf-Token",
		"X-Amz-Security-Token", "X-Amz-Signature", "sessionToken", "new_password", "user[password]", "private_key", "client_secret", "AWS_SECRET_ACCESS_KEY",
		"password_confirmation", "password1", "passwordHash", "sig", "client_assertion", "SAMLResponse"} {
		if !Name(n) {
			t.Errorf("%s would be recorded", n)
		}
	}
	for _, n := range []string{"token_type", "max_tokens", "key", "Content-Type", "design", "secretary", "id", "signature_version", "X-Request-Id"} {
		if Name(n) {
			t.Errorf("%s would be masked", n)
		}
	}
}
