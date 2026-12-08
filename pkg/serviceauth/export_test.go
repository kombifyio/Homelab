package serviceauth

// ResetForTest clears the cached Ed25519 environment for external boundary
// tests in package serviceauth_test.
var ResetForTest = reset
