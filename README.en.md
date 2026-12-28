# 竹简 zfeed

[简体中文](README.md) | **English**

A minimalist, single-container, self-hosted RSS reader. Built for exactly one person.

## Screenshots

| Reading · light | Reading · dark |
| --- | --- |
| ![Three-column reader UI (light)](docs/screenshots/reader-light.png) | ![Three-column reader UI (dark)](docs/screenshots/reader-dark.png) |
| **Settings page** | **Narrow screens · list → article** |
| ![Settings page](docs/screenshots/settings.png) | ![Two-screen narrow layout](docs/screenshots/mobile.png) |

## What it is / what it is not

One person, on a LAN, no multi-user. The backend is a single Go binary plus SQLite; the
frontend is server-rendered HTML with a small amount of vanilla JS — no node, no build chain,
no frontend framework.

No AI summaries, no accounts, no full-text search. They are listed here so you can tell at a
glance whether this fits.

## Features

**Subscribing and feed management**

- Paste a site's homepage: the feed is discovered from its `<link rel="alternate">` tag.
  Pasting a feed URL directly works too
- A feed is fetched once on creation, so articles show up immediately
- Per feed you can rename it and set its own refresh interval and cache limit, all edited inline
  in the feed table on the settings page
- Deleting a feed deletes its articles along with it
- The source list in the sidebar shows the favicon and the unread count. Right-clicking a feed
  offers "mark all as read"
- The most recent error lives in the status column of the feed table on the settings page
  (hover for the reason)
- OPML import / export: standard OPML 2.0; import only adds, duplicate URLs are skipped, and
  nested outlines in the file are flattened into plain feeds. Import does not fetch
  synchronously — new feeds are left to the scheduler, which picks them up within a minute.
  One file may be up to 5MB and hold at most 2000 feeds

**Scheduled fetching**

- Each feed refreshes on its own interval, 30 minutes by default, in three steps: 10 / 30 / 60 minutes
- Global concurrency is capped so one slow feed cannot stall the others
- Failures back off 5 minutes → 10 minutes → 30 minutes → 2 hours, never shorter than the
  feed's own interval (10 minutes minimum, so the first two steps land on 10 minutes),
  so a broken feed is not hammered
- Conditional requests: `If-None-Match` / `If-Modified-Since` are sent, and a 304 skips parsing
  and storing entirely

**Article list and reading**

- Wide screens (≥900px) get three columns — navigation and feeds / article list / article — and the vertical lines between columns can be dragged to resize them (double-click resets to defaults).
  Narrow screens (<900px) get two panes: list and article
- Sorted by publish time, newest first; rows are separated by 1px hairline rules, unread items
  are shown in bold ink with no left colour bar, and the title turns accent-coloured on hover
- The list uses cursor-based "load more", not page numbers. Right-clicking the list refreshes it
  in place (first page only, active filter untouched)
- Articles that have a thumbnail show a preview on the right of the list row (fixed 84px wide,
  16:9), also loaded through the built-in proxy
- Images are loaded through a built-in proxy, which sidesteps hotlink protection
- No-image mode: one checkbox in the reading panel of settings hides article images and list
  thumbnails; hidden images are not downloaded
- The article toolbar has an image toggle: it overrides the setting for the current article only,
  never writes settings or the database, and resets when you switch articles
- Full-text extraction: opening an article fetches and caches its body automatically (fixed
  behavior, no toggle); on failure the original summary is kept (there is no manual retry
  button in the toolbar)

**Read state**

- Read on open: opening an article marks it read, with no toggle. The row stays in the list until
  the next refresh, so it does not vanish under the cursor
- Mark a single article read or unread
- "Mark all read" per feed, from the right-click menu on a feed in the sidebar (touch devices have
  no right-click, so there is no such entry there)
- Unread counts update live

**Stars and retention**

- Star individual articles and browse them in a dedicated view
- Starred articles are permanently exempt from cache trimming, so a busy feed cannot push them out
- The per-feed cache limit has four steps only — 20 / 50 / 100 / 200 articles, 50 by default.
  Trimming runs after each fetch (starred exempt, unread not exempt)
- Manual purge: the storage panel in settings has one "clear (stars kept)" button. It deletes
  every unstarred article (read and unread alike) together with their cached full text, asks
  for confirmation, cannot be undone, leaves feeds intact, and reclaims database space afterwards

**Keyword filtering**

- The settings page holds one global keyword list; add tags one at a time, remove a single one
  with ×, and the whole list is submitted at once on save
- Or right-click an article in the list → "Block keywords": the title is split into word chips,
  pick the ones to block (or type an extra word) and they are appended to the same global list;
  words already blocked are marked and cannot be picked again (article rows only, blank list area
  disables the item)
- If the title or the body matches any keyword, the article is dropped **before** it is stored —
  it never takes cache space and never shows up in the list
- ASCII is compared case-insensitively (`Spam` matches `spam`); CJK matches literally
- Only new articles are blocked: changing the rules never makes already-stored articles vanish.
  To clear history use "clear (stars kept)"
- One keyword may be up to 64 characters, at most 200 keywords; going over is a clear error
  rather than a silent truncation

**Appearance and access**

- Light / dark / follow-system themes, follow-system by default
- A favicon is fetched once when the feed is created and stored locally. Only png / ico / jpeg /
  webp / gif are accepted; SVG is explicitly rejected
- No login, no token, no access gate at all — open a browser and it works, which also means
  anyone on the same Wi-Fi can read it

## Page map

![UI map: sidebar (navigation and feeds), stream (article list), reader (article), plus the toolbar, settings gear and column splitters](docs/screenshots/ui-map.en.png)

Wide screens (≥900px) show three columns with draggable dividers; narrow screens (<900px) collapse to two panes —
list then article — and the "List" button at the top-left of the article goes back.

That is the whole site — just these addresses:

| Path | Page |
| --- | --- |
| `/` | Main reader: all articles |
| `/?view=unread` | Unread articles |
| `/?feedId=<id>` | Articles of a single feed |
| `/starred` | Starred articles |
| `/settings` | Settings page (single-column panels, see below) |
| `/healthz` | Health check, returns 200 when healthy |

The settings page has seven panels, top to bottom:

| Panel | Anchor | Contents |
| --- | --- | --- |
| Add feed | `#add-feed` | Paste a site homepage or feed URL and click "Add" |
| Feeds | `#feeds-panel` | Table: title, URL, interval, limit, status, delete |
| Keyword filter | `#keywords` | Add/remove keyword chips; matches are never stored |
| Reading | — | No-image mode (this browser only) |
| Appearance | — | Light / dark / follow system (this browser only) |
| Storage | `#storage` | Database path, counts, clear all non-starred articles |
| Import / export | `#opml` | Export OPML, choose a file to import OPML |

The footer shows the current version.

## Quick start

### Option 1: build locally (works today)

```bash
git clone https://github.com/tt22yui/zfeed.git
cd zfeed
docker build --build-arg VERSION="$(cat VERSION)" -t zfeed .
docker run -d --name zfeed -p 9080:9080 -v zfeed-data:/data --restart unless-stopped zfeed
```

`--build-arg VERSION="$(cat VERSION)"` is not optional. The version baked into the image comes
from that build argument; omit it and the image is stamped `dev`, which is what the settings
footer will show. The single source of truth for the version is the `VERSION` file in the repo root.

### Option 2: pull a prebuilt image (available after the first release)

```bash
docker run -d --name zfeed -p 9080:9080 -v zfeed-data:/data --restart unless-stopped ghcr.io/tt22yui/zfeed:latest
```

The image is built by a pipeline triggered on tag push and published to `ghcr.io/tt22yui/zfeed`,
so that address only resolves once the first tag has been pushed. Until then use option 1.

### Option 3: docker compose

The [`docker-compose.yml`](docker-compose.yml) in the repo root is a ready-made example (it pulls
from an Aliyun ACR mirror and uses `./data:/data`). Adjust the image and data directory as the
comments explain, then run `docker compose up -d`.

Then open <http://localhost:9080>. The first visit is an empty screen — click the gear icon at the
top of the sidebar to open settings and paste a feed URL into the "Add feed" panel.

## Run from source (no Docker)

```bash
go build -o zfeed .
ZFEED_DATA_DIR=./data ./zfeed
```

**`ZFEED_DATA_DIR` must be set explicitly.** The default is `/data`, which is fine inside a
container but means writing to the filesystem root when run directly on a host — on Windows
that is the root of the current drive.

Two helper subcommands:

- `./zfeed -version` prints the version and exits
- `./zfeed -healthcheck` probes the local `/healthz`, used by the container HEALTHCHECK
  (the image has no shell and no curl)

## Configuration

Everything is read from environment variables; there is no config file.

| Variable | Default | Notes |
| --- | --- | --- |
| `ZFEED_PORT` | `9080` | Listening port |
| `ZFEED_DATA_DIR` | `/data` | The only directory that needs to persist |
| `ZFEED_LOG_LEVEL` | `info` | One of `debug` / `warn` / `error` |

## Data and backup

All state lives in a single directory at `/data`: `/data/zfeed.db` (SQLite in WAL mode) and
`/data/icons/` (stored favicons). Backing up means copying that directory; moving to another
machine means mounting it again.

Both mount styles work, and they get their ownership from different places:

- **Named volume**: `-v zfeed-data:/data` — ownership comes from the image.
- **Host directory** (bind mount; the "folder mapping" in Synology / Zspace panels is the same
  thing): `-v /srv/zfeed:/data`. It hides the image's `/data` entirely, so ownership is whatever
  the host says — usually root or the NAS admin account.

**Since 0.1.3 ownership is fixed automatically; there is nothing to do by hand.** The container
starts as root, checks the owner of `/data` before writing anything, recursively changes it to
`65532:65532` when it does not match, then immediately drops to nonroot (uid 65532). Root exists
only for that instant — the HTTP server always runs as nonroot.

If the log shows `open /data/zfeed.lock: permission denied`:

- **0.1.3 and later**: check that the host directory mapping is read-write. A read-only mount
  cannot be re-owned — that is the only case that still needs you.
- **0.1.2 and earlier**: for a host directory run `chown -R 65532:65532 <host-dir>`; for a named
  volume created by an old image, `docker volume rm zfeed-data` and let `docker run` recreate it.

One kind of mount makes self-healing fail outright: NFS / SMB shares that are writable but do not
allow ownership changes. On 0.1.3 the program reports the permission error and exits at startup.
Switch to a named volume or a local directory rather than granting more privileges. The same
applies to `user: "1000:1000"` in compose — the process then never starts as root, self-healing
does not run at all, and removing `user:` is the fix; the program drops to 65532 on its own.

With a host directory mount, never delete the data directory to work around this: the database
and icons exist only there. Back it up first.

One more warning: with a host directory mount the program **really does change the owner of that
directory and everything inside it to 65532** (without it nothing can be written). So do not share
that directory with another service — use a named volume instead, or that service's files get
re-owned too.

## Security note

There is **no authentication** — anyone who can reach the port can read and write everything.
It belongs on a LAN or an internal network.

There is no access token, no login page and no cookie allow-list here — that is a deliberate
product decision ("stay lightweight"), not an unfinished feature. The only defence left is the
CSRF middleware, which stops *some other site you are browsing* from issuing delete-feed or
mark-read requests on your behalf; it does not stop someone on the same Wi-Fi from simply
opening the page.

To expose it to an untrusted network, put a reverse proxy in front for TLS and access control.

### Kubernetes

The image no longer pins a run-as user, so `securityContext.runAsNonRoot: true` is now rejected by
the kubelet (`image will run as root`); set `runAsUser: 65532` / `runAsGroup: 65532` explicitly —
but then the program is not root, **self-healing does not apply** and ownership is yours to arrange
(chown in an init job, or a storage class that sets it) — or leave `runAsNonRoot` unset and let the
program start as root and drop privileges right after fixing ownership. NFS / SMB mounts cannot be
re-owned either; use a named volume. Single-host setups (docker, Synology, Zspace) are unaffected.

## Tech stack

| Component | Why |
| --- | --- |
| Go 1.27 | Single binary, easy cross-compilation, static linking fits into distroless |
| `net/http` | Standard-library routing only, no framework to carry |
| `modernc.org/sqlite` | Pure Go, so `CGO_ENABLED=0` still produces a static binary |
| `gofeed` | One parser for RSS / Atom / JSON Feed |
| `go-readability` | Extracts the article body during full-text fetch |
| `bluemonday` | Whitelist sanitizing of article HTML, so feed content is never injected raw |
| `html/template` + vanilla JS | Server-rendered, no node build chain |

## Status

Early version. The subscribe → fetch → read path works end to end and is enough for daily
personal use.

Not done yet:

- A prominent indicator for feeds that keep failing (only a status column on the settings page today)

## License

[Apache-2.0](LICENSE).
