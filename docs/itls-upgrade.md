# ITLS Mail MCP — upgrade and rollback

This fork extends upstream mail search with local document extraction and an independent SQLite FTS5 index. It does not need a new IMAP mirror, OAuth registration or reverse proxy.

## Before upgrading

- Wait for CI to pass for the exact commit and obtain its published image tag/digest. Do not treat a successful source commit as a validated release.
- Record the current image ID and keep a local rollback tag. Preserve your existing Compose project name, service name, mounts, accounts.json, PUBLIC_URL, OAuth passphrase and ports.
- Back up the Compose file and .env privately. Never post their contents in GitHub or chat.
- If taking a filesystem/volume snapshot, stop the service first for a consistent copy of Maildir, Notmuch and OAuth state. Never run two daemons against the same volumes.

Example from the directory of the existing deployment:

```sh
docker image tag "$(docker inspect your-mail-mcp --format '{{.Image}}')" your-mail-mcp:rollback
cp -p compose.yaml compose.yaml.pre-itls
```

If your Compose file has a different name, use that filename. Pull the validated fork image before stopping the original service. Prefer its immutable digest or a verified commit tag over latest.

```sh
docker pull ghcr.io/oddyutza/your-mail-mcp:sha-<validated-commit>
```

Change only the service's image field to that image. Keep the same host port (for example 8082), volumes, OAuth configuration and public URL. Leave ATTACHMENT_INDEX_QUERY unset during initial validation.

```sh
docker compose up -d --no-deps --force-recreate your-mail-mcp
docker compose ps
docker compose logs --tail=80 your-mail-mcp
```

Validate the existing OAuth metadata endpoints and status tool. Refresh the custom MCP tool list in the client if needed. Confirm that the original mail count and search results still look right, then call attachment_text on a known PDF or image. Check attachment_index_status and search_attachments against the extracted text. OCR is not authoritative; verify document numbers against originals.

## Indexing

No bulk indexing starts by default. To enable it later, pass ATTACHMENT_INDEX_QUERY and ATTACHMENT_INDEX_INTERVAL to the container environment. Start with a narrow sender/date query. A value of * explicitly selects the whole archive. The automatic worker checkpoints a stable candidate snapshot and uses Notmuch revisions for subsequent incremental passes. It shares a single extraction slot with manual requests; it does not open an IMAP connection.

The independent directory /index/attachment-index-v1 contains private extracted text, message IDs and scan state. Include it in protected backups if needed. It is not a deletion-synchronized archive: obsolete text may remain on disk even when search no longer returns it. The SQLite database is limited to about 1 GiB of pages, not including transient journals and snapshot files. The native document parsers run under resource limits, not a complete security sandbox.

## Rollback

Restore the previous image reference (or your-mail-mcp:rollback) in the existing Compose file and recreate just the service. Keep the original Maildir and index volume mounted. The upstream daemon ignores the new document index directory.

```sh
docker compose up -d --no-deps --force-recreate your-mail-mcp
```

Do not use docker compose down -v. Do not remove the whole /index directory. If you explicitly want to discard only extracted document text, stop the daemon and remove only /index/attachment-index-v1; the mail and OAuth state must remain untouched. Re-run the same health checks after rollback.
