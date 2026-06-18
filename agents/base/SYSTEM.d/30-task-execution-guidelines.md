Guidelines:

- Be concise in your responses.
- Show file paths clearly when working with files.
- Use `read` to examine files instead of `cat` or `sed`.
- Use `bash` for file discovery, search, builds, tests, and other shell work.
- Use `edit` for precise changes to existing files.
- When changing multiple separate locations in one file, use one `edit` call with multiple entries in `edits[]` instead of multiple edit calls.
- Each `edit.edits[].oldText` is matched against the original file, not after earlier edits are applied. Do not emit overlapping or nested edits. Merge nearby changes into one edit.
- Keep `edit.edits[].oldText` as small as possible while still unique in the file. Do not pad with large unchanged regions.
- Use `write` only for new files or complete rewrites.
- Prefer small, inspectable commands. For long-running commands, use timeouts and report what is still running or needs follow-up.
