# Sharing tiered storage through FUSE and Samba

**Proposal, 2026-12-23.** KaliumStorage has no native FUSE mount or Samba module today. Filesystem integration remains deferred pending design approval, a threat model, migration planning and cost estimates.

The goal is to let local Linux applications and SMB clients open the same path even when its contents move between SSD, HDD and S3-compatible storage. For example, a photo editor should be able to reopen an older RAW file by its original name after an administrator approves retirement of the local copy.

## Recommended architecture

```text
SMB clients -> Samba ----+
                         +-> Linux FUSE mount -> internal/fuse --+
Local applications ------+                                       |
                                                                 v
Web UI and WebDAV ---------------------------------------> shared vfs.Service
                                                                 |
                                                         files.Service / SLM
                                                                 |
                                                       local disks and S3
```

Build an optional Linux adapter with [go-fuse](https://github.com/hanwen/go-fuse) inside the server process. Export the mounted directory through a standard Samba share. Keep the mount outside every backing storage root to prevent recursion. Sharing a backing directory directly would bypass KaliumStorage permissions, access tracking and tier selection.

| Option | Benefit | Cost |
| --- | --- | --- |
| Native Go FUSE adapter | Local applications and Samba use one mount and the existing server services. | Implement filesystem semantics and manage mount availability. |
| Samba VFS module | Samba supports per-share backends through `vfs objects`, as [vfs_ceph](https://www.samba.org/samba/docs/current/man-html/vfs_ceph.8.html) demonstrates. | Maintain a Samba module and a bridge to the running Go service. Local applications still need a mount. |
| [rclone mount](https://rclone.org/commands/rclone_mount/) over [WebDAV](https://rclone.org/webdav/) | Try the workflow without server changes. | HTTP and cache overhead. Cached writes can reach the server after close. |

## Read-only prototype

Configure an rclone WebDAV remote named `kaliumstorage` for a dedicated test account. With an empty mount directory, run the following as the Unix account that will read the mount.

```sh
rclone mount kaliumstorage: /mnt/kaliumstorage --read-only
```

An example Samba share for a single test user follows. Replace `photo_test` with the Samba user mapped to the mounting Unix account. Verify access under that identity before enabling the share. FUSE restricts access to the mount owner by default. If Samba needs access from other identities, review local permissions before enabling `--allow-other`.

```ini
[Photos]
    path = /mnt/kaliumstorage
    read only = yes
    valid users = photo_test
```

Keep the underlying empty directory inaccessible to share users when unmounted. Require a healthy mount before serving the share and disable the share on mount loss. All requests through this mount use one WebDAV identity. A shared mount cannot enforce distinct KaliumStorage accounts based on SMB login alone.

## Native adapter

Use the same singleton `vfs.Service` as WebDAV and the web UI so all clients share path locks and permission checks.

| Filesystem request | Proposed handling |
| --- | --- |
| Lookup, attributes and directory listing | Use `Stat` and `Children`. Derive stable inode identities from logical file IDs. |
| Open and read at an offset | Provide an authorized VFS read handle backed by `files.Service.Open`. Keep concurrent offsets independent and bind the handle to a file generation. |
| Create, truncate and random writes | Stage edits locally. Commit through `Put` with a create or version precondition to detect conflicting edits. |
| Create directory, remove and rename | Use `Mkdir`, `Delete` and `Move` with the caller's permissions and applicable locks. |

[Storage Lifecycle Management](STORAGE-LIFECYCLE.md) documents transparent reads and guarded retirement. Keep placement decisions in SLM. A verified tier copy alone does not authorize removal of the source. Automatic promotion of frequently read files would require a separate policy decision.

## Remote Windows drives

Test Samba over QUIC before building a Windows mount client. It gives Windows 11 users a native drive through the same server-side FUSE adapter as LAN clients. Use rclone over HTTPS as a baseline now. Consider a dedicated client if kernel support, network restrictions, offline access or measured performance justify it.

```text
Windows Explorer
  G: via native SMB -> QUIC (UDP 443) -> Samba -> Linux FUSE -> shared VFS
  G: via WinFsp     -> HTTPS (TCP 443) -> WebDAV ------------> shared VFS
```

These are alternative mappings. Disconnect one before reusing its drive letter. Both paths should keep tier selection on the server.

### Native SMB over QUIC

[Samba 4.23](https://www.samba.org/samba/history/samba-4.23.0.html) introduced SMB3 over QUIC for servers and clients. The [Samba configuration manual](https://www.samba.org/samba/docs/current/man-html/smb.conf.5.html) lists the Linux [quic.ko module](https://github.com/lxin/quic) as a server prerequisite. Verify the distribution build, kernel compatibility, module signing and upgrade procedure on the target host. Treat production readiness as an open question.

For a lab test, combine the read-only Photos share above with this global transport setting. Configure Samba TLS separately with a server certificate trusted by Windows and valid for the DNS name used in the mapping.

```ini
[global]
    server smb transports = +quic
```

The plus sign retains existing transports. Limit TCP 445 to trusted networks and allow UDP 443 only where required. Check for an existing HTTP/3 listener on the same address and UDP port. A conventional HTTPS reverse proxy does not forward SMB traffic. QUIC provides TLS 1.3 transport protection. Samba still authenticates users and the mount still needs an explicit KaliumStorage identity.

On a [Windows 11 client](https://learn.microsoft.com/en-us/windows-server/storage/file-server/smb-over-quic), force QUIC so a successful TCP connection cannot mask a failed test.

```powershell
net use G: \\files.example.com\Photos /TRANSPORT:QUIC
```

This path requires no WinFsp installation or separate VPN when the client can reach the QUIC endpoint directly. Test on a restricted network first. Confirm the forced mapping fails with UDP blocked and with an untrusted certificate. Check reconnects after network changes. SMB provides locking and random I/O at the protocol layer, but the FUSE adapter must preserve those semantics across WebDAV and SMB.

### Windows WebDAV baseline

Install [WinFsp](https://winfsp.dev/) and [rclone](https://rclone.org/commands/rclone_mount/). Configure a WebDAV remote named `kaliumstorage` with the user's credentials and URL `https://files.example.com/remote.php/dav/files/USERNAME/`. Run in the Windows session that uses Explorer. This path needs no Samba or server-side FUSE.

```powershell
rclone mount kaliumstorage: G: --network-mode --read-only --vfs-cache-mode full --vfs-cache-max-size 200G --vfs-cache-max-age 168h --dir-cache-time 5m --cache-dir C:\KaliumStorageCache
```

Use a private NTFS cache directory. Full mode caches downloaded ranges in sparse files. The size target can be exceeded while files are open. The example allows stale directory listings for up to five minutes under normal caching. Keep the trial read-only because cached writes can remain local after close.

### When to build a dedicated client

Keep existing sync as an option. A proposed KaliumStorageClient mount could share a Go cache and request engine across WinFsp on Windows, FUSE3 on Linux and macFUSE on macOS. Offer on-demand reads, a persistent SSD cache and optionally pinned offline folders. Start with WebDAV over HTTPS. Existing support includes range reads, conditional writes, chunked uploads and persisted DAV locks. Large Depth 1 listings return the entire directory, and chunked upload alone does not provide in-place edits.

For a RAW photo library, cache metadata separately from file contents. Fetch previews when available, prefetch sequential reads and key cached ranges by file identity and generation. Revalidate before mixing cached and remote ranges. Journal pending writes durably, never evict dirty data before verified commit, and preserve both versions on a reconnect conflict.

If measurements justify a dedicated API, start with HTTP/2 over HTTPS. These routes are design sketches only.

| Proposed operation | Purpose |
| --- | --- |
| `GET /fs/v1/list`, `POST /fs/v1/stat` | Page directory entries and batch metadata requests. |
| `POST /fs/v1/open`, `GET /fs/v1/read` | Bind a handle and range reads to one generation. |
| `PATCH /fs/v1/write`, `POST /fs/v1/commit` | Stage modified ranges and publish atomically against the expected version with retry-safe commits. |
| `POST /fs/v1/rename` | Apply an authorized rename through the shared VFS. |
| `GET /fs/v1/changes`, `GET /fs/v1/events` | Resume from a change cursor and invalidate caches on live updates. |

SMB over a VPN remains an option for managed networks. SFTP would require another server integration. gRPC could carry the same operations over HTTP/2. Evaluate HTTP/3 only if network measurements warrant another transport.

## Rollout and acceptance tests

1. Compare read-only WinFsp over WebDAV, local FUSE, LAN SMB and forced SMB over QUIC on the same dataset. Record cold and warm cache results, network latency and bytes transferred. Measure directory listing time, first-byte latency, random reads and sequential throughput through both local and SMB paths.
2. With disposable files, verify paths, IDs and SHA-256 before and after approved source retirement. Check access tracking, open handles during migration, unavailable tiers and corrupt replicas. A failed read must never appear as an empty file.
3. Before enabling writes, define what successful `fsync` guarantees. Test crash recovery, full staging disks, failed uploads, application saves using temporary files and rename, and conflicting WebDAV edits. Preserve recoverable staged data on failure.
4. Before multi-user use, define identity mapping, ACLs, extended attributes, SMB locking and cache invalidation across protocols. Test permission revocation and mount loss with active clients.
