# Verification

## Upstream pin

| | |
|---|---|
| Upstream | `shane-mason/FieldStation42` |
| SHA | `c313f7dd622991a7ef58b46fa7c24d6b11037270` |
| Python deps | `test/integration/fs42/requirements.lock` (upstream's `install/requirements.in` is unpinned) |
| Sandbox | linux/arm64 `debian:trixie-slim`, Python 3.13, ffmpeg 7.1, `python3-tk` (required by upstream tests) |
| Installed on the Pi | No prior FS42 install. The pinned SHA with a `requirements.lock` venv installs and runs ([pi-setup.md](pi-setup.md#fs42-test-install)) |

`make wp0` (and CI) verifies the pin against the synthetic library.

## Upstream behavior verified at the pin

When changing the pin, re-read the upstream source listed for each rule. Check IDs refer to `run_poc.sh` (`poc:`) and `run_activation.sh` (`act:`).

| Behavior (rule in [fs42-integration.md](fs42-integration.md)) | Upstream source | Check |
|---|---|---|
| Appends accept only `day`/`week`/`month` | `fs42/liquid_schedule.py` `_extend` | |
| `add_week` ends at next Monday's operating-hours start; a new schedule starts at local midnight | `_extend`, `fs42/timings.py` `next_week` | poc:W00c, W00d |
| `bump_dir` with media is required, even when `commercial_free` | `fs42/catalog.py` `find_bump`, `make_reel_block` | poc with `BUMP_MODE=empty` |
| Exit 0 on failure; failures are printed as `I had failures:` | `station_42.py` `main`, `print_outcome` | poc:F01, F02 |
| No station names = all stations; no argv = web server | `station_42.py` `build_parser`, end of `main` | |
| No schema validation at load; invalid files skipped | `fs42/station_io.py` `load_and_process_all_stations`, `validate_station_config` | poc:S01–S03 |
| All paths cwd-relative | `fs42/station_manager.py`, `fs42/station_io.py` | poc:I01, I02 |
| Uppercase link extension not found | `fs42/media_processor.py` `_find_media` | poc:H01 |
| Corrupt target skipped | `process_one` | poc:H02 |
| Dangling link aborts catalog build | `rich_find_media` | poc:H03 |
| Directory symlinks followed recursively | `_rfind_media` | poc:H04 |
| A slot `tags` list splits the hour evenly by position; `min_duration`/`max_duration` apply per position, to random picks only | `fs42/slot_reader.py` `get_tag_from_slot`, `fs42/liquid_schedule.py` `_fill`, `_slot_duration_limit` | |
| `week_overrides` keyed `"Month D"` or `"Month D - Month D"` (may wrap the year) replace matching hours only; `date_overrides` take precedence; overlapping keys resolve in dict order; February 29 matches only in leap years | `fs42/slot_reader.py` `get_slot`, `_get_week_override`, `_date_key_matches`; `fs42/config_processor.py` `_process_week_overrides` | |
| Subfolder names parsed as hints | `_process_subs`, `fs42/schedule_hint.py` `FOLDER_HINT_KLASSES` | |
| Missing tag dir → 0 clips, fails at schedule | `fs42/catalog.py` `_scan_directory` | poc:H05 |
| `--rebuild_catalog` deletes the station's schedule | `station_42.py` `rebuild_catalogs` | act:A03 |
| ffprobe results cached by realpath; rebuilds still stat targets and read `.nfo` sidecars | `fs42/fluid_builder.py`, `fs42/fluid_statements.py` | |
| Selected channel stored as an index | `field_player.py` `load_channel_index` | act:P05 |
| Block timestamps stored as `isoformat(sep=" ")` text | `fs42/liquid_io.py` `get_liquid_block_at` | |
| Same file in two stations: separate catalog rows, concurrent airing allowed | `fs42/catalog_io.py` (unique `station, tag, path`) | poc:C03–C08, W04 |
| Stopped-snapshot promotion and rollback preserve unmanaged stations | n/a | act:A06, P04, B01–B04 |
| `runtime/channel.socket` direct tune needs `{"command":"direct","channel":N}`; any non-object payload (e.g. `7`) tunes up | `field_player.py` `main_loop`, `fs42/fs42_server/api/player.py` | Pi |
| Player writes only under cwd `runtime/`; MPV is spawned with `--fs --idle --force-window` over `runtime/mpv.socket` and no config files | `fs42/station_player.py`, `field_player.py` | Pi |
| One MPV instance serves all channels; tuning joins mid-item at the wall-clock offset | `field_player.py` `main_loop` | Pi |

## Pi

Setup, credentials, mounts and undo steps are in [pi-setup.md](pi-setup.md).

- Raspberry Pi 4 Model B, 4 GB, Debian 13 (trixie) arm64, Python 3.13, ffmpeg 7.1, mpv 0.40. X11 via LightDM + Openbox on `:0`.
- Audio: mpv's default output (PipeWire) reaches the TV over HDMI.
- Network is Wi-Fi only. Decoding a 17 Mbit/s 1080p H.264 + DTS-HD MA file read over SMB runs at about 2.5× realtime on the CPU. `h264_v4l2m2m` is no faster.
- NAS: with the read-only SMB mount, writes fail with `EROFS`, including as root. Enforce read-only on the NAS side too.
- The player's HTTP API starts unless `--no_server` is passed.
- The player's on-screen title comes from the link filename, so link names need real titles.
- Plex on Windows reports drive paths (`X:\<folder>\...`). A `windows`-style `pathmap` mapping from the drive root to the SMB mount resolves them. Checked against file sizes.
- The SMB mount is case-insensitive. A wrong-case path opens, but `realpath` keeps the given case, so use Plex's exact case when building links.
- A Plex item can have several `Media`/`Part` versions. Pick one explicitly.

## Plex API (PMS 1.43, Windows host)

Checked with `cmd/plexcheck` and curl from the Pi. `internal/plex` and `plextest` encode these.

- Responses are XML unless the request sends `Accept: application/json`. A request without a token gets 401.
- `X-Plex-Container-Start` and `X-Plex-Container-Size` work as query parameters. Pages carry `totalSize` (also the `X-Plex-Container-Total-Size` header). A start past the end returns `size: 0`.
- `/library/sections/{key}/all?type=N` lists one kind (1 movie, 2 show, 3 season, 4 episode) with `Media[].Part[].file` included, so no detail request is needed for paths. `includeGuids=1` adds `Guid[]` (`imdb://`, `tmdb://`, `tvdb://`).
- List responses return at most two genres per item. Episodes and seasons have no `Genre`. `/library/sections/{key}/genre?type=N` plus `/all?genre=<id>` lists each genre's members: about 20 s for a 4,000-movie library. For 466 sampled movies and shows, the result matched the detail record's genres exactly.
- `/library/metadata/{ratingKey}` has full genres, but some first-time requests take about 10 s each, so fetching details for a whole library can take hours.
- Some part paths come back in Windows extended-length form (`\\?\X:\...`). `pathmap` reads them as the plain drive or UNC path.
- Versions per item go far past two (one episode had 51), which suggests Plex has merged files that aren't the same item. The catalog must flag high version counts for review, not pick from them silently.
- Full scan of every library on the Pi over Wi-Fi: about 45 s for the metadata, about 22 s for the genre pass, and about 65 s to `stat` all of the roughly 55,000 mapped files. Every path mapped, and every mapped path was a regular file.

## Open items (require the Pi)

- A Plex library can have locations on more than one drive. Every location needs a mapping, and a location without one must be reported, not guessed.
- Confirmation that the NAS account is read-only on the NAS side.
- Player behavior when a reset or append happens during playback.
- How the API key is passed (`fs42/fs42_server/auth.py`); tuning via `GET /player/channels/{n}`.
- How the `LiveScheduleAgent` top-up interacts with the `--add_day` horizon loop.
- Sequence semantics, and features longer than their slot. WP2 rejects strict sequence and marathon rules until these are tested.
- Chapter-scan cost, NAS probe latency over NFS/SMB, Pi 4 on-screen playback of 1080p and seek per codec, DST, and link count versus build time.
