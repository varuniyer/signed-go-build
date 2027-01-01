// The commands of this module import TOML-to-JSON and Tink's AES key wrap. The module is apart from the root's, so the
// program at the root compiles without either.
module signed-go-build/ci

go 1.27

require (
	TOML-to-JSON v0.0.0
	github.com/tink-crypto/tink-go/v2 v2.9.0
	signed-go-build v0.0.0
)

replace (
	TOML-to-JSON => ../../TOML-to-JSON
	signed-go-build => ..
)
