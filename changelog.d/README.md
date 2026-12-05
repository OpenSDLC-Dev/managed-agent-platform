# Unreleased changelog entries

Add one fragment per affected release-note group for a notable change. Describe what changed for readers and include the issue or PR number when available. For example, a fix to file uploads could use `file-upload.fixed.md` and explain what the caller now receives.

Run `go run ./tools/changelog check` to validate the current fragments. Add `-h` for the accepted filename pattern and size limit. The [release procedure](../docs/RELEASING.md) covers assembly and archiving.

Keep design decisions in the plan, acceptance evidence in [HISTORY.md](../docs/HISTORY.md) and wire differences in [DIVERGENCES.md](../docs/DIVERGENCES.md). Link a longer account when it helps a release-note reader.
