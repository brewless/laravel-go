package brewless

import "crypto/subtle"

// same says whether two secrets are the same, in time that depends only on
// the length of what was given, like PHP's hash_equals.
func same(known, given string) bool {
	return subtle.ConstantTimeCompare([]byte(known), []byte(given)) == 1
}

// accepted says whether what was given is one of the secrets. Every secret
// is compared, so the answer costs the same whichever one matched.
func accepted(secrets []string, given string) bool {
	ok := false
	for _, secret := range secrets {
		ok = same(secret, given) || ok
	}

	return ok
}
