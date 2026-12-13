module github.com/crgimenes/glaze/examples

go 1.27.5

require (
	github.com/crgimenes/devengine v0.0.20
	github.com/crgimenes/filo v0.1.5
	github.com/crgimenes/glaze v0.0.81
	github.com/crgimenes/native v0.1.18
)

require (
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/ebitengine/purego v0.11.3 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.2.1 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/term v0.49.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	modernc.org/libc v1.83.2 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.13.2 // indirect
	modernc.org/sqlite v1.64.0 // indirect
)

// Examples always build against the glaze in this repo, not a published tag.
replace github.com/crgimenes/glaze => ../
