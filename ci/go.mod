// The commands of this module prompt for a token through PBKDF2-passwords, whose checkout stands beside this
// repository's. The module is apart from the root's, so the program at the root compiles without that checkout.
module signed-go-build/ci

go 1.27

require (
	PBKDF2-passwords v0.0.0
	signed-go-build v0.0.0
)

replace (
	PBKDF2-passwords => ../../PBKDF2-passwords
	signed-go-build => ..
)
