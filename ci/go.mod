// The commands of this module import PBKDF2-passwords and TOML-to-JSON. The module is apart from the root's, so the
// program at the root compiles without their checkouts.
module signed-go-build/ci

go 1.27

require (
	PBKDF2-passwords v0.0.0
	TOML-to-JSON v0.0.0
	signed-go-build v0.0.0
)

replace (
	PBKDF2-passwords => ../../PBKDF2-passwords
	TOML-to-JSON => ../../TOML-to-JSON
	signed-go-build => ..
)
