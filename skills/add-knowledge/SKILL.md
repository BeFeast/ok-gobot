---
name: add-knowledge
description: Save incoming knowledge to the configured Obsidian vault, following the vault's own placement contract.
---

# Add Knowledge

Use this workflow when the user asks to save a discovery, article, tool, or other knowledge in Obsidian.

1. Work only through the configured `obsidian` tool. If it is unavailable, report that `obsidian.vault_dir` or `OKGOBOT_OBSIDIAN_VAULT_DIR` must be configured.
2. Find the placement contract before writing. If the vault has `@Schema/layout.yaml`, read it and follow it: write only under its existing top-level folders (the tool refuses a new top-level folder), with loose material in its inbox layer and domain material in its state or log layer. Otherwise read the vault root and the nearest conventions note, and place the note in the best existing domain folder. Never reuse a folder path only because older notes or earlier replies used it.
3. Use `obsidian search` and `obsidian list` before writing. Update a clear existing match instead of creating a duplicate.
4. New filenames use `kebab-case.md`. Include the frontmatter fields the vault's schema requires (commonly `type`, `area`, `created`, `updated`, `tags`) and source links when known.
5. Structure the note as `Overview`, `Key Facts`, `Links / Sources`, and `Status`; add `Comparison` only when useful.
6. Preserve prior content and source links on update. Never store credentials or raw secrets.
7. Read the final note back and report its vault-relative path.
