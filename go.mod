module github.com/apteva/server

go 1.26.12

require (
	github.com/Masterminds/semver/v3 v3.2.1
	github.com/dop251/goja v0.0.0-20250630131328-58d95d85e994
	golang.org/x/crypto v0.60.0
	modernc.org/sqlite v1.50.0
)

require gopkg.in/yaml.v3 v3.0.1

require (
	github.com/decred/dcrd/dcrec/secp256k1/v4 v4.4.1
	github.com/oschwald/maxminddb-golang/v2 v2.5.0
	golang.org/x/net v0.64.0
)

require (
	github.com/dlclark/regexp2 v1.11.4 // indirect
	github.com/go-sourcemap/sourcemap v2.1.3+incompatible // indirect
	github.com/google/pprof v0.0.0-20250317173921-a4b03ec1a45e // indirect
	github.com/open-banking-io/clients/go v0.5.0
	golang.org/x/text v0.44.0 // indirect
)

require (
	github.com/apteva/app-sdk v0.133.1-0.20261222142203-104a05c571ac
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/sys v0.50.0
	modernc.org/libc v1.72.0 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
)

replace github.com/apteva/app-sdk => ../app-sdk
