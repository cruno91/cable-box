# Pi setup

Operator runbook for the CRT Pi: what it connects to, credentials, the NAS mount, and the FS42 install. Each section ends with its undo steps. Placeholders: `<nas-host>`, `<share>`, `<plex-host>`, `<user>` (the Pi login user).

## Connections

```mermaid
flowchart LR
  P[Pi: FS42 + mpv] -- "SMB3, TCP 445, read-only<br/>/mnt/nas-media" --> N[(NAS share &lt;share&gt;)]
  P -- "HTTP, TCP 32400<br/>X-Plex-Token" --> X[Plex Media Server]
  X -- "SMB, drive letter" --> N
  P -- HDMI --> T[CRT]
```

| From | To | Protocol | Credential | Used for |
|---|---|---|---|---|
| Pi | `//<nas-host>/<share>` | SMB 3.0, read-only mount | `/etc/cablebox/nas-media.cred` | Media files for link targets and playback |
| Pi | `http://<plex-host>:32400` | Plex HTTP API | `/etc/cablebox/plex-token.header` | Metadata and file paths (sync) |
| Plex server | NAS share | SMB, as a drive letter | Plex host's own | Plex reports paths as `X:\...` |

- Plex paths map to the Pi with a `windows`-style `internal/pathmap` mapping from the drive root (`X:\`) to `/mnt/nas-media`. A library location on a drive with no mapping is reported as unreachable.
- Nothing listens on the Pi for these connections. Run the FS42 player with `--no_server` unless the HTTP API is needed.

## Credentials

Both files are written by the operator in their own SSH session, never pasted into tools or chat. Code and agents only pass the file path or check the file with `stat`; they never read it.

| File | Format | Owner/mode |
|---|---|---|
| `/etc/cablebox/nas-media.cred` | `username=...` / `password=...` (mount.cifs credentials file) | `root:root 0600` |
| `/etc/cablebox/plex-token.header` | `X-Plex-Token: ...` (curl header file) | `root:root 0600` |

The NAS account should have read-only permission on `<share>` only. Plex has no read-only owner token: the token grants full admin access to the Plex server.

### Create

```bash
ssh -t <user>@<pi>
sudo install -d -m 0700 -o root -g root /etc/cablebox

# NAS
sudo bash -c 'umask 077
read -rp "NAS username: " u
read -rsp "NAS password: " p; echo
printf "username=%s\npassword=%s\n" "$u" "$p" > /etc/cablebox/nas-media.cred
unset u p'

# Plex: Plex Web → an item → ⋯ → Get Info → View XML; the token is the X-Plex-Token URL parameter
sudo bash -c 'umask 077
read -rsp "Plex token: " t; echo
printf "X-Plex-Token: %s\n" "$t" > /etc/cablebox/plex-token.header
unset t'
```

`read -s` keeps secrets off the screen and out of shell history. `umask 077` creates the files `0600`.

### Verify without reading

```bash
sudo stat -c '%U:%G %a %n' /etc/cablebox /etc/cablebox/*
sudo grep -cE '^(username|password)=.' /etc/cablebox/nas-media.cred     # expect 2
sudo grep -cE '^X-Plex-Token: .{8,}$' /etc/cablebox/plex-token.header   # expect 1
sudo smbclient -L //<nas-host> -A /etc/cablebox/nas-media.cred -m SMB3 -g   # lists shares
sudo curl -s -o /dev/null -w '%{http_code}\n' -H @/etc/cablebox/plex-token.header \
  http://<plex-host>:32400/library/sections                              # expect 200
```

### Rotate

Re-run the create command for that file. After an NAS password change, remount: `sudo umount /mnt/nas-media` (the automount remounts on next access).

### Undo

```bash
sudo shred -u /etc/cablebox/nas-media.cred /etc/cablebox/plex-token.header
sudo rmdir /etc/cablebox
```

To invalidate a Plex token that may have leaked, sign out of all devices in the Plex account settings.

## NAS automount

A systemd `.mount` + `.automount` pair. Only the automount is enabled.

- Boot never waits on Wi-Fi or the NAS; the share mounts on first access to `/mnt/nas-media`.
- If the NAS is down, access fails with an error instead of showing an empty directory.
- No fstab entry.

Unit names come from `systemd-escape -p /mnt/nas-media` → `mnt-nas\x2dmedia`.

`/etc/systemd/system/mnt-nas\x2dmedia.mount`:

```ini
[Unit]
Description=cablebox NAS media share (read-only)
Wants=network-online.target
After=network-online.target

[Mount]
What=//<nas-host>/<share>
Where=/mnt/nas-media
Type=cifs
Options=ro,credentials=/etc/cablebox/nas-media.cred,vers=3.0,nosuid,nodev,noexec,file_mode=0444,dir_mode=0555,uid=<user>,gid=<user>,iocharset=utf8,soft,_netdev
TimeoutSec=30
```

`/etc/systemd/system/mnt-nas\x2dmedia.automount`:

```ini
[Unit]
Description=cablebox NAS media share automount (read-only)

[Automount]
Where=/mnt/nas-media

[Install]
WantedBy=multi-user.target
```

### Install

Requires `cifs-utils` and the credentials file.

```bash
sudo systemd-analyze verify '/etc/systemd/system/mnt-nas\x2dmedia.mount' '/etc/systemd/system/mnt-nas\x2dmedia.automount'
sudo systemctl daemon-reload
sudo systemctl enable --now 'mnt-nas\x2dmedia.automount'
```

### Verify

```bash
systemctl is-active 'mnt-nas\x2dmedia.automount'           # active
ls /mnt/nas-media >/dev/null && systemctl is-active 'mnt-nas\x2dmedia.mount'   # active
findmnt -no OPTIONS -t cifs /mnt/nas-media | tr , '\n' | grep -x ro
sudo touch /mnt/nas-media/.ro-test                          # must fail: Read-only file system
```

`findmnt` also lists the `autofs` trigger as `rw`; that layer holds no files.

### Undo

```bash
sudo systemctl disable --now 'mnt-nas\x2dmedia.automount'
sudo systemctl stop 'mnt-nas\x2dmedia.mount'
sudo rm '/etc/systemd/system/mnt-nas\x2dmedia.mount' '/etc/systemd/system/mnt-nas\x2dmedia.automount'
sudo systemctl daemon-reload
sudo rmdir /mnt/nas-media
```

## FS42 test install

A disposable install under `~/cablebox-test`, with no services or autostart. It doesn't touch the display, EDID, LightDM or mpv config.

### Install

```bash
sudo apt-get install -y --no-install-recommends sqlite3 jq smbclient
mkdir -p ~/cablebox-test && cd ~/cablebox-test
git clone https://github.com/shane-mason/FieldStation42 fs42
git -C fs42 checkout --detach <pinned SHA from VERIFICATION.md>
cd fs42 && python3 -m venv env && env/bin/pip install -r <repo>/test/integration/fs42/requirements.lock
```

Workspaces follow [fs42-integration.md](fs42-integration.md#workspaces).

### Run and stop the player

From the workspace directory:

```bash
DISPLAY=:0 XAUTHORITY=~/.Xauthority setsid ~/cablebox-test/fs42/env/bin/python \
  ~/cablebox-test/fs42/field_player.py --no_server -l player.log &
echo '{"command":"direct","channel":3}' > runtime/channel.socket   # tune
kill -TERM -- -<player pid>                                          # stop; mpv exits with it
```

### Undo

```bash
pkill -f field_player.py; pkill -f 'input-ipc-server=runtime/mpv.socket'
rm -rf ~/cablebox-test
sudo apt-get remove sqlite3 jq smbclient   # only if nothing else uses them
```

## Plex check

`cmd/plexcheck` scans the Plex libraries through `internal/plex`, maps every file path with `pathmap`, and prints a JSON report: scan completeness, version and multipart counts, unmapped paths, genre coverage and, with `-stat`, files that are missing on the mount. It only sends GET requests to Plex and writes nothing. The token file is root-only, so `sudo cat` pipes it in and the check itself runs as `<user>`.

```bash
# on the dev machine
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o .work/bin/plexcheck ./cmd/plexcheck
scp .work/bin/plexcheck <user>@<pi>:cablebox-test/bin/plexcheck

# on the Pi
sudo cat /etc/cablebox/plex-token.header | ~/cablebox-test/bin/plexcheck \
  -url http://<plex-host>:32400 -token-file /dev/stdin \
  -map 'windows:X:\=/mnt/nas-media' -stat > ~/cablebox-test/evidence/plexcheck.json
```

Flags: `-sections 1,2` (default: all movie and show libraries), `-genres=false` skips the genre pass, and `-details N` times detail requests for the first N items.

Undo: `rm -rf ~/cablebox-test/bin` (or the whole test install, above).

## CRT display backup

`~/crt-profile-backup-<date>.tar.gz` holds the CRT files (`/boot/firmware/{cmdline,config}.txt`, EDID firmware and initramfs hook, `lightdm.conf`, `crt-display-setup.sh`, and the EDID tools in `~`). Refresh it after any display change, then compare it with the live files:

```bash
d=$(mktemp -d); tar -xzf ~/crt-profile-backup-<date>.tar.gz -C "$d"
(cd "$d" && find . -type f | while read f; do sudo cmp -s "$f" "/${f#./}" && echo "same /${f#./}" || echo "DIFFERS /${f#./}"; done)
rm -rf "$d"
```
