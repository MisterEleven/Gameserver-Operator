# Pelican compatibility matrix

Reference: [Panel v1.0.1](https://github.com/pelican/panel/tree/v1.0.1) and [Wings v1.0.0](https://github.com/pelican/wings/tree/v1.0.0). A route returning HTTP success in a unit test does not count as a stock UI acceptance result.

| Workflow | Protocol surface | Evidence / status |
|---|---|---|
| Node heartbeat | `GET /api/system` | Basic node probe verified on LOTR; extended diagnostics unsupported |
| Create, install | `POST /api/servers`, remote settings and install callback | One Vanilla profile verified through stock Panel creation service and client join; two-slot provisioning also verified via stock Panel creation service on LOTR: distinct UUIDs/PVCs, both installed/running; Playwright verified both cards show observed uptime after the fix and opened both console pages. Client join on the multislot ports was not tested. A provisioning timeout reports failure and preserves the failed slot and its data (unit tested) |
| Server list, state | `GET /api/servers`, `GET /api/servers/{uuid}` | Current-generation ready state verified by stock Panel daemon client; the opt-in observed power mode reports Offline only after scale-down and pod exit |
| Start, stop, restart, kill | `POST /api/servers/{uuid}/power` | Start, stop, and restart verified in stock Panel Playwright on the disposable node; target reused its PVC and the other server was unaffected. Kill unsupported |
| Config sync, reinstall, removal | Server `/sync`, `/reinstall` and `DELETE` | Unsupported; removal must retain world data |
| Console and live stats | Server `/ws` browser session and event stream | Stock Panel WSS status, bounded rolling logs, `list`/`say` commands, and measured CPU and memory verified with Playwright on the disposable node. Arbitrary commands, lossless log streaming, disk and network metrics unsupported |
| Files and SFTP | Server `/files`, signed download/upload, separate SFTP listener | Local tests pass for gateway list/read/write/mkdir relay and key-authenticated read-only SFTP against a confined world runtime. No LOTR deployment or Panel browser acceptance yet; signed transfer, archive, deletion, SFTP writes, and native Panel SFTP authentication remain unsupported |
| Backups and restores | Backup operations and remote completion callbacks | Unsupported through Panel; operator CSI backups are separate |
| Transfers | Node/server transfer operations and remote callbacks | Unsupported |
| Plugin | Catalog package and review | Pending |

Not a Docker compatibility layer: host mounts, privileged workloads, and arbitrary Egg images or install scripts are not supported. Treat other Panel/Wings versions as untested until run through the same matrix.
