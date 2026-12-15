# Third-party code

Linked into the binary (from `go version -m`):

| Module | Version | License |
|---|---|---|
| modernc.org/sqlite | v1.62.0 | BSD-3-Clause |
| github.com/okinjp/fediprobe | v0.1.0 | MIT |
| modernc.org/libc | v1.80.1 | BSD-3-Clause |
| modernc.org/mathutil | v1.7.1 | BSD-3-Clause |
| modernc.org/memory | v1.12.1 | BSD-3-Clause |
| golang.org/x/sys | v0.49.0 | BSD-3-Clause |
| github.com/google/uuid | v1.6.0 | BSD-3-Clause |
| github.com/remyoudompheng/bigfft | v0.0.0-20230129092748-24d4a6f8daec | BSD-3-Clause |
| github.com/dustin/go-humanize | v1.1.0 | MIT |

Specifications only (no code copied): Misskey API / MiAuth / MFM documentation,
ActivityPub. Code from Misskey, Mastodon, kmyblue (AGPL-3.0) must not be copied
or translated into this repository. mfm.js (MIT) may be ported if its copyright
notice is added here; the current `internal/mfm` is an independent stripper.
