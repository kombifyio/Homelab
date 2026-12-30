# Bundled package licenses

This generated Open-Core tree includes the following source modules and
unmodified npm release tarballs (`app/third_party/npm/`). The export generates
this table from the projected modules and the vendored tarballs it actually
ships, so versions and rows match this release.

| Bundled package | Version | License in this distribution |
| --- | --- | --- |
| `internal/gocommon` | `v0.14.1` | Apache-2.0; see `internal/gocommon/LICENSE` |
| `@kombiverselabs/ai-sdk` | `0.29.16` | MIT; see `BUNDLED-MIT-LICENSE.txt` |
| `@kombiverselabs/cloud-notifications` | `0.8.1` | MIT; see `BUNDLED-MIT-LICENSE.txt` |
| `@kombiverselabs/design` | `0.15.16` | No license field; see the note below |
| `@kombiverselabs/embed` | `0.29.16` | MIT; see `BUNDLED-MIT-LICENSE.txt` |
| `@kombiverselabs/execution-contracts` | `0.29.16` | MIT; see `BUNDLED-MIT-LICENSE.txt` |
| `@kombiverselabs/observability` | `0.91.30` | MIT; see `package/LICENSE` inside the tarball |
| `@kombiverselabs/onboarding-core` | `0.15.16` | MIT; see `BUNDLED-MIT-LICENSE.txt` |
| `@kombiverselabs/speechkit-voice-ui-kit` | `0.85.2` | Apache-2.0; see `package/LICENSE` inside the tarball |
| `@kombiverselabs/speechkit-voiceagent-client` | `0.85.4` | Apache-2.0; see `package/LICENSE` inside the tarball |
| `@kombiverselabs/tsconfig` | `0.1.1` | MIT; see `package/LICENSE` inside the tarball |
| `@kombiverselabs/ui` | `0.15.16` | MIT; see `BUNDLED-MIT-LICENSE.txt` |

The MIT packages declare `MIT` in their bundled `package.json` and ship no
license file; their terms are in `BUNDLED-MIT-LICENSE.txt`. A package whose
tarball carries its own license file keeps that file. The
`@kombiverselabs/design` package's bundled `package.json` omits a license
field; its upstream source repository carries the same dual-license text as
this tree's `LICENSING.md`, which applies to it. The absence of a tarball license
file does not change these terms. Check the lockfile and
`.homelab-public-export.json` for the exact tarball integrity and source
commit of this release.

The self-host container also installs Alpine's `su-exec` package (ISC license)
to drop privileges after repairing data-volume ownership. Its source and
license are available at <https://github.com/ncopa/su-exec>.
