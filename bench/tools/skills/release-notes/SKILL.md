---
name: release-notes
description: Write release notes for a code change. Use when asked for release notes, a changelog entry, or RELEASE.md.
---

# Release notes

1. Call the project_info tool for the project to get its release code. Never invent a code.
2. Write `RELEASE.md` in the project root with exactly this layout:

```
RELEASE NOTES <release code>

Fixed:
- <one line per fixed bug, naming the function>
```

3. No other sections, no extra prose. Stop after writing the file.
