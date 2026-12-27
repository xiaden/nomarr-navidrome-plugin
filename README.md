# Nomarr Navidrome plugin

Personal playlists, mood mixes and a better Instant Mix for
[Navidrome](https://www.navidrome.org/), chosen by how songs actually sound.
The plugin connects Navidrome to
[Nomarr](https://github.com/xiaden/nomarr), which analyses
your library's audio. It needs a running Nomarr.

![Playlists the plugin wrote for one user](docs/images/playlists.png)

## What you get

- **Personal playlists, every night**, for each user you choose: Your Mix,
  Discover Weekly, Hidden Gems, Your Favorites and one mix per genre you play
  ("Your Rock Mix", "Your Metal Mix", …), built from that user's own plays.
- **Mood mixes**: Happy, Sad, Aggressive, Relaxed and Party Mix,
  seeded from what the user played recently, so "Happy" is their kind of happy.
- **Instant Mix by sound**: Navidrome's Instant Mix gets songs that sound like
  the one you started from, not just songs by similar artists.

Playlists are ordinary Navidrome playlists owned by the user, so every
Subsonic app shows them (Symfonium, Feishin, the web player…). Each night's
run replaces the songs in place, so the playlists keep their place in your apps.

![A generated mix](docs/images/mix.png)

## Compatibility

| | Version |
| --- | --- |
| Navidrome | **0.64.2 or newer.** Built against the Navidrome plugin kit (PDK) of 0.64.2; tested on 0.64.2 and 0.65.0. Older versions lack the matcher and scrobble-history services it needs. |
| Nomarr | **1.0.0 or newer.** The plugin and Nomarr share the `/api/v1/navidrome/*` API, so update them together. |
| Navidrome settings | Plugins on (`Plugins.Enabled`, the default). Scrobble history on (`EnableScrobbleHistory`, the default): personal playlists are built from it. |

Nomarr and Navidrome only need to hold the same songs: tracks pass between
them as title, artist, album and duration. They can run on different machines,
and Navidrome can be a hosted instance outside your network.

## Quick start

These steps install the standard package, which works with any Nomarr: on
the same Docker network, elsewhere on the LAN, or behind a public hostname.

1. **Get the package.** Download `nomarr.ndp` from the latest
   [release](https://github.com/xiaden/nomarr-navidrome-plugin/releases).
   To pin the hosts it may call, build your own instead (see [Build](#build)).
2. **Install it.** Copy the file into Navidrome's plugins folder: `plugins/`
   inside Navidrome's data folder (`/data/plugins` in the Docker image; on
   PikaPods, upload it to `data/plugins/` over SFTP). In Navidrome's web UI,
   as an admin, open the **Plugins** page (`/app/#/plugin`) and click
   **Rescan**.
3. **Get an enrolment code from Nomarr.** In Nomarr, open
   **Playlists → Navidrome** and click **Create enrolment code** on the
   **Navidrome plugin** card. The code lets the plugin sign itself in, so no
   password or API key goes into Navidrome. It is valid for 15 minutes and
   works once. (Without the web UI, see [Enrolment](#enrolment) for the API
   call.)

4. **Fill in the plugin's settings.** Open the **nomarr** plugin:
   - **Nomarr API URL**: how Navidrome reaches Nomarr, e.g. `http://nomarr:8356`.
   - **Enrolment Code**: the `code` from step 3.
   - Tick **Enable Personal Playlists**. They are made at **Playlist Time**
     (03:00) in **Time Zone** (a zone name such as `Pacific/Guam`; empty is
     UTC, which is what most hosted servers run on), daily or weekly on a
     chosen day.
   - Under **Playlist Users**, click **+** for each person who should get
     playlists, and enter their Navidrome username. Every playlist type and
     mood is on by default; untick what they don't want. Unticking every
     type means no playlists of those types, and unticking every mood means
     no mood mixes.
   - Turn on **Allow all users** (or pick the same users) and
     **Allow all libraries**. The plugin needs both to read plays and write
     playlists.
   - Click **Save**, then switch the plugin on at the top of the page.

   ![The plugin's settings in Navidrome, one user expanded](docs/images/settings.png)

5. **Turn on Instant Mix by sound (optional).** Add `nomarr` to the front of
   Navidrome's agents list (`ND_AGENTS`, or `Agents` in the config file),
   before the agents already there, e.g. `nomarr,lastfm`, and restart
   Navidrome. Other agents are still used when Nomarr has no answer.
6. **Check it.** Navidrome's log should show
   `nomarr: enrolled with Nomarr as client …`. The first playlists appear after
   the next scheduled run. To see them sooner, set the schedule a few minutes
   ahead, save, and set it back afterwards. A user needs at least one play in
   the last year to get playlists; apps such as Symfonium show new playlists
   after their next sync.

Stuck? See [Troubleshooting](#troubleshooting).

## Build

Needs Go 1.27 (the Makefile pins `GOTOOLCHAIN=go1.27.5`; `go.mod` names the same toolchain), `make`, `jq` and `zip`.

The standard package lets the plugin call any host (`requiredHosts: ["*"]`,
the form Navidrome provides for plugins that call a server the admin
configures), because Nomarr's address is yours to choose and is often a
private one. The plugin itself keeps the credential safe: it sends it only to
the Nomarr that issued it (a changed `nomarr_url` needs a new enrolment
code), and refuses plain `http://` unless Nomarr is on the local network (a
single-label name such as `nomarr`, a `.local`/`.lan`/`.home.arpa`/`.internal`
name, or a private or loopback IP).

To narrow what the plugin can reach further, pin the hosts at build time:

```bash
make test
make package                                                 # any Nomarr: dist/nomarr.ndp
make package NOMARR_HOSTS="nomarr.example.org" NAME=public   # pinned to a public hostname
make package NOMARR_HOSTS="nomarr 172.18.0.0/16" NAME=lan    # pinned: Docker name + its network
```

`NOMARR_HOSTS` is a space-separated list of hostnames (`*.example.org` wildcards
work), IPs or CIDRs, and replaces the manifest's `requiredHosts`. Navidrome
refuses private and loopback addresses unless an IP or CIDR covering them is
listed, so a pinned LAN build also lists the Docker network's subnet
(`docker network inspect <net> --format '{{range .IPAM.Config}}{{.Subnet}}{{end}}'`).
The output is `dist/nomarr[-NAME].ndp`, and `dist/` is not committed.

GitHub is a push mirror of the Gitea forge, which holds `main` and the tags.
To release, set the version in `manifest.json` and `main.go`, add its
`CHANGELOG.md` section, commit, tag `vX.Y.Z`, and push both in one push
(`git push origin main vX.Y.Z`). Two pushes seconds apart start two mirror
syncs that can collide, and the tag then misses GitHub (re-sync the mirror
in the repo settings). The mirror carries the tag to GitHub, where `create-release.yml` builds
`nomarr.ndp` and publishes the release with that changelog section as its
notes. `build.yml` tests and packages every push and pull request.

On the Gitea forge the same package is built by Mana's Navidrome plugin unit
(`.forge/packages/navidrome/nomarr/plugin.yaml`; checks in
`.forge/testing/pre.yaml`): every pull request and push to `main` builds a
package as a workflow artifact, and a `vX.Y.Z` tag matching the
`manifest.json` version attaches it to the Gitea release as `nomarr.ndp`,
the same standard package.

## Install (reference)

The [Quick start](#quick-start) covers these steps; this is the short form.

1. Copy the `.ndp` into Navidrome's plugins folder (`<DataFolder>/plugins`
   by default, `/data/plugins` in the Docker image). On PikaPods, enable SFTP for
   the pod and upload the file to `data/plugins/`.
2. Plugins are enabled by default (`Plugins.Enabled`). In the Navidrome web UI,
   open **Plugins** and click **Rescan**, or restart Navidrome.
3. Open the nomarr plugin, then:
   - grant it **library** access (the matcher needs it),
   - grant it the **users** whose playlists it writes,
   - fill in the configuration below, then enable it.
4. To use Nomarr for Instant Mix, add `nomarr` to Navidrome's `Agents` list
   (`ND_AGENTS`), ahead of the agents it should be tried before.

The same steps from the command line: `navidrome plugin edit nomarr --config '<json>' --users alice --all-libraries`,
then `navidrome plugin enable nomarr`. `navidrome plugin validate file.ndp` checks a package.

## Configuration

| Setting | Required | Meaning |
| --- | --- | --- |
| `nomarr_url` | yes | Base URL of Nomarr, e.g. `http://nomarr:8356` or `https://nomarr.example.org`. Its host must be in the build's `NOMARR_HOSTS`. |
| `enrolment_code` | first start | One-time code from Nomarr. Spent once; see below. |
| `backbone_id` | no | Embedding backbone for Instant Mix (default `effnet`). |
| `pp_enabled` | no | Turn scheduled personal playlists on. |
| `pp_schedule_time` | no | When to make them, 24-hour `HH:MM` (default `03:00`). |
| `pp_time_zone` | no | Zone name for the time and day, e.g. `Pacific/Guam`; daylight saving is followed. Empty is UTC. |
| `pp_frequency` | no | `daily` (default) or `weekly`. On weekly the other days still check the seasonal mixes, so a holiday mix appears and goes with its window. |
| `pp_weekday` | for weekly | The day, counted in `pp_time_zone` (`monday` … `sunday`). |
| `users` | for playlists | Users to generate playlists for (see below). |

The settings hold no secret: Navidrome returns plugin settings verbatim to
every admin (`GET /api/plugin`), so a key stored there is readable by anyone
with admin rights.

### Enrolment

1. In Nomarr, create a code (valid 15 minutes, single use): **Playlists →
   Navidrome → Create enrolment code**. The same card lists the plugins that
   are signed in, each with **Sign out** to revoke it. Without the web UI, use
   the web API with a session token (log in with the admin password, then ask
   for a code):

   ```bash
   TOKEN=$(curl -s -X POST http://nomarr:8356/api/web/authentication/login \
     -H 'Content-Type: application/json' -d '{"password":"<admin password>"}' | jq -r .session_token)
   curl -s -X POST http://nomarr:8356/api/web/api-key/navidrome-enrolment-code \
     -H "Authorization: Bearer $TOKEN"
   ```

   The response holds the `code` and its `expires_at`. A session token lasts 24 hours.
2. Put it in `enrolment_code` and save (or enable) the plugin.
3. On start the plugin trades the code at `POST /api/v1/navidrome/enroll` for
   its own client credential and, if Nomarr has one configured
   (`NOMARR_NAVIDROME_CF_ACCESS_FILE`), a Cloudflare Access service token. It
   keeps both in its KV store, which no Navidrome API exposes, and logs
   `enrolled with Nomarr as client …`.
4. Clear `enrolment_code` and save: the plugin keeps its credential. The
   settings page masks the code, but Navidrome's API still returns it to every
   admin. A refused code leaves earlier credentials in use.

Nomarr lists clients at `GET /api/web/api-key/navidrome-clients` and revokes
one with `DELETE /api/web/api-key/navidrome-clients/{id}`. After a revoke, enter
a new code. Nomarr's own API key still works on the plugin endpoints but is no
longer needed by the plugin.

### Reaching Nomarr from outside the LAN

The plugin never follows redirects, so a Cloudflare Access login redirect is
reported as one ("redirected, most likely to a Cloudflare Access login") and
not mistaken for an answer. Behind Access, `/api/v1/navidrome/enroll` needs a
bypass (it is called before the plugin has the service token); every other
path stays behind the token, and Nomarr still checks the credential. Use
`https://` for any URL that leaves the LAN.

## How it fits into Navidrome

Navidrome plugins can't serve HTTP: the plugin adds no URL to Navidrome and
no page to its web UI. Navidrome calls into it through the plugin hooks below,
and it calls back through Navidrome's host services.

### Hooks Navidrome calls

| Hook | When | What the plugin does |
| --- | --- | --- |
| `lifecycle.OnInit` | the plugin loads, or its settings are saved | Reads the settings, creates its task queue and (re)schedules the nightly run. Enrols with Nomarr if the code changed. |
| `scheduler.OnCallback` | hourly, at the minute of `pp_schedule_time` | Does nothing except in the set local hour; then queues one job per user in `users` (once per local day) and returns at once (every hook call is capped at 30 s). Navidrome's cron runs on the server's clock and its images carry no time zone data, so the plugin carries Go's zone data and works out the local time itself. |
| `taskworker.OnTaskExecute` | each queued job | Runs one step for one user: plays, describe, generate, write, commit, cleanup or mood. See [Personal playlists](#personal-playlists). |
| `metadata.GetSimilarSongsByTrack` | Instant Mix, with `nomarr` in `Agents` | Asks Nomarr for songs that sound like the seed. See [Instant Mix](#instant-mix). |

Not implemented, so Navidrome asks its other agents for them: the other
metadata hooks (`GetArtistMBID`, `GetArtistURL`, `GetArtistBiography`,
`GetSimilarArtists`, `GetArtistImages`, `GetArtistTopSongs`, `GetAlbumInfo`,
`GetAlbumImages`, `GetSimilarSongsByAlbum`, `GetSimilarSongsByArtist`), and the
`scrobbler`, `lyrics`, `sonicsimilarity` and `websocket` capabilities.

### Navidrome services it uses

These are the permissions in `manifest.json`; Navidrome shows each with its
reason on the plugin's page.

| Permission | Used for |
| --- | --- |
| `http` | Calls to Nomarr only, at the hosts fixed in the package. |
| `scrobbleRetriever` | Reading each configured user's play history (scrobbles). |
| `matcher` + `library` | Turning Nomarr's title/artist/album/duration descriptors into songs in your library, and describing played songs to Nomarr. |
| `subsonicapi` + `users` | As each configured user: `getPlaylists` (find playlists the user owns), `createPlaylist` (create one, or replace its songs), `updatePlaylist` (only to set the owner in the name and the plugin's comment) and `deletePlaylist` (only genre mixes the plugin wrote and Nomarr no longer returns, and its seasonal mixes out of season). No other Subsonic call. |
| `scheduler`, `taskqueue` | The nightly run, and one small job at a time after it. |
| `kvstore` | The plugin's Nomarr credential, its record of the genre mixes it wrote, and each user's play count, played tracks and mood history while the nightly run uses them (up to 32 MB). |

## Nomarr endpoints

The plugin calls four endpoints, all `POST` with JSON bodies, under the
`nomarr_url` setting. Each request carries `User-Agent:
nomarr-navidrome-plugin/<version>`, the plugin's enrolled credential as
`Authorization: Bearer …`, and, when Nomarr issued one, a Cloudflare Access
service token (`CF-Access-Client-Id` / `CF-Access-Client-Secret`). Redirects
are never followed.

| Endpoint | Called | Timeout, attempts |
| --- | --- | --- |
| `/api/v1/navidrome/enroll` | Once, to trade the enrolment code for a credential (sent without one). | 10 s, 2 |
| `/api/v1/navidrome/similar-track` | Each Instant Mix: the seed song's descriptor. | 30 s, 1 |
| `/api/v1/navidrome/playlist/generate` | Each night, once per user and playlist type: the user's 200 most played songs of the year (`plays`, title/artist/album/album artist/duration/track/disc, play count, last play). | 25 s, 1 (the job queue retries twice, a minute apart) |
| `/api/v1/navidrome/mood-mix` | Each night, once per user and mood: the user's recent play history (`history`). | 20 s, 1 (same job retries) |
| `GET /api/v1/navidrome/seasons` | Each night, once per user: the seasons, their windows and whether each is in season. | 15 s, 1 (same job retries) |

Not used by the plugin:

- `mood-mix` with a single `seed` song instead of `history`. The endpoint
  accepts either; the plugin always sends history.
- Everything under `/api/web/navidrome/` (previews, templates, static
  playlists, playlist push, song sync, status). That is Nomarr's own web UI,
  which logs in with a session, not the plugin's credential.
- `/api/web/api-key/navidrome-enrolment-code` and
  `/api/web/api-key/navidrome-clients`: the admin creates codes and revokes
  clients there (see [Enrolment](#enrolment)); the plugin never calls them.

The request and response models are in Nomarr's
[`nomarr/interfaces/api/v1/navidrome_v1_if.py`](https://github.com/xiaden/nomarr/blob/develop/nomarr/interfaces/api/v1/navidrome_v1_if.py).

## Instant Mix

1. Navidrome asks the plugin for tracks similar to a seed track.
2. The plugin looks the seed up through the matcher (by id) to get its album,
   duration and track number, falling back to the title and artist Navidrome sent.
3. It POSTs the seed descriptor to `POST /api/v1/navidrome/similar-track`
   (one attempt, 30 s timeout to cover Nomarr's first search after a restart;
   on error Navidrome falls back to its other agents).
4. Nomarr's descriptors go back to Navidrome as song references. Navidrome's own
   matcher resolves them: fuzzy title + artist, ranked by album and duration.
   Tracks not in this library are dropped.

## Personal playlists

Navidrome stops any plugin call after 30 seconds, so the scheduled run only
queues work. A task queue (one job at a time, two retries a minute apart)
then runs one small job per step for each user in `users`:

1. **plays**: count every scrobble of the user's from the last 365 days, one
   page of 5,000 (Navidrome's largest) per job, queuing the next page until
   the year is read; then keep the 200 most played and every track played in
   the last 28 days. Each page is one indexed read on Navidrome (by user and
   time, resuming from the last page's timestamp), so a page costs the same
   however deep into the year it is, and a 50,000-play year is 10 jobs. The
   count so far is kept in the plugin's KV store between jobs, not in the job
   itself, so it is not limited by Navidrome's 1 MB task payload; it is
   deleted once the year is ranked.
2. **describe**: describe those tracks through the matcher. The tracks and
   their descriptions are kept in the KV store between jobs too, as is the
   mood history the step leaves for the **mood** jobs (replaced each night).
3. **generate**: one job per enabled playlist type, so each Nomarr call stays
   short. Each sends the top 200 (Nomarr's fixed limit) as `plays` to
   `POST /api/v1/navidrome/playlist/generate` with that single
   `playlist_type` (25 s timeout). Nomarr builds the user's taste from all of
   them and counts every track sent as already played. Nomarr resolves each played track to
   its own song and reports how many it could not find (`missing_songs`, in
   the log). Each returned playlist gets a **write** job; after the
   genre call, a **cleanup** job runs. **describe** also queues one **mood** job
   per mood.
4. **write**: match the playlist against the library as that user, so only
   tracks they can see are used; then **commit** writes it with Subsonic
   `createPlaylist` as that user. Each name carries its owner, for example
   "Discover Weekly · alice": Navidrome shows an admin every user's playlists,
   and without the owner they all look alike. Each also carries the comment
   "Made by Nomarr from your listening; its tracks are replaced on every
   run.", which is how the plugin knows the playlist is its own. A playlist
   the plugin wrote for the user has its tracks replaced and keeps its id, so
   favourites and pins in players survive the nightly run; one written under
   an earlier username (the user was renamed in Navidrome) is renamed in
   place. Playlists from before 0.14.0, which have no comment, are adopted
   when named "Discover Weekly" or "Discover Weekly · alice" and get the
   comment. A user's own playlist with any other name, and another user's
   playlist, are never touched.
   When fewer than `min_songs` of the songs are in the library (generated
   playlists only; mood mixes are not held to it), the playlist
   is left as it was.

Matching is the slow step on a busy server. **describe** and **write** match
10 tracks at a time and stop after 12 s, queueing themselves again with the
rest, so no job comes near the 30 s limit.

One user's failure is logged and does not stop the others. A user without
scrobbles in the window is skipped.

```json
[
  { "username": "alice", "enabled_types": ["familiar", "discovery", "genre"], "max_songs": 30 },
  { "username": "bob" }
]
```

| Field | Default | Meaning |
| --- | --- | --- |
| `username` | required | Navidrome username. The plugin must be granted this user. |
| `enabled_types` | all five | Playlist types to write: any of `familiar`, `discovery`, `hidden_gems`, `universal`, `genre`. `[]` (every type unticked) turns them off. |
| `max_songs` | Nomarr's config (50) | Most tracks per playlist. |
| `min_songs` | Nomarr's config (10) | Nomarr skips playlists with fewer tracks; the plugin also skips one with fewer found in this library (only when set; not mood mixes). |
| `max_genre_playlists` | Nomarr's config (5) | 1-25. |
| `moods` | all five | Mood mixes to write: any of `happy`, `sad`, `aggressive`, `relaxed`, `party`. `[]` turns them off. `danceable` (dropped in Nomarr 1.0) is ignored. |
| `seasonal` | `in_season` | Seasonal mixes and songs: `in_season`, `always` or `off` (see [Seasonal mixes](#seasonal-mixes)). |

Playlist names come from Nomarr (e.g. "Discover Weekly", "Your Rock Mix").

Genre mixes come and go with what the user plays. The **cleanup** job deletes
the user's genre mixes that Nomarr no longer returns, and only ones the plugin
wrote: names it recorded as genre mixes on an earlier run (in its KV store).
The first time, before any record exists, it removes the user's "Your … Mix"
playlists that carry the plugin's comment, or that were written between
2026-12-17 and 2026-12-24 (before playlists carried it), and are not in this
run's answer. A mix whose delete fails stays in the record and the job is
retried. Mood mixes and every playlist in the current answer are never
deleted. Switching the genre type off leaves the existing genre mixes as they
are.

### Mood mixes

After a user's playlists, each mood in `moods` (all five when unset) becomes
the user's playlist "Happy Mix", "Sad Mix", "Aggressive Mix", "Relaxed Mix",
or "Party Mix" (with the owner added, as above). Navidrome gives plugins no UI of their own, so
playlists are how mood mixes reach the player. Nomarr 1.0 dropped the danceable
mood, so the plugin deletes the "Danceable Mix" it wrote, once per user.

1. The **plays** job also collects the user's play history for mood seeding:
   the time of every play in the last 28 days, and the year's play count for
   each of their 200 most played tracks and every track played in those 28
   days, at most 5,000 tracks (Nomarr's limit), most played first.
2. Each mood is its own queued job. It sends that history to
   `POST /api/v1/navidrome/mood-mix` (20 s timeout), and Nomarr picks the seed:
   - only plays of songs that carry the mood count;
   - the window starts at 7 days and widens a week at a time until it holds
     at least 3 such plays, up to 4 weeks; past that, the year's play counts
     are used;
   - each play's weight halves for every week of age;
   - the seed is the weighted medoid of those songs in the mood's own subspace.
   Nomarr returns songs carrying the mood, ranked by how close their kind of
   it is to the seed's. When nothing played carries the mood, Nomarr answers
   404 and the existing playlist is left as it was.
3. The songs are matched and written like the other playlists. `max_songs`
   sets the length (default 50, at most 100).

### Seasonal mixes

Songs a person marks in Nomarr for a season (**Curate › Seasonal**:
Christmas, Halloween, Valentine's and the other holidays Nomarr lists) make
that season's mix ("Your Christmas Mix · alice") during its window. Nomarr
holds the windows (**Settings › Season dates**) and which seasons are kept
out: their songs stay out of the everyday mixes (by default Christmas and
Halloween; a love song stays in Discover Weekly all year).

After the generate jobs, a **seasons** job asks Nomarr for the seasons
(`GET /api/v1/navidrome/seasons`, 15 s timeout). For each season it wants, it
queues a generate job with `playlist_type` `seasonal` and the `season`
(skipping a season with no confirmed songs); Nomarr ranks that season's
songs by the user's taste. Several seasons can be in their window at once. For each season it does
not want, it deletes the user's mix of that season, if the plugin wrote one
(it records the name in its KV store, and deletes only a playlist with the
plugin's comment). Genre cleanup never deletes a recorded seasonal mix, though
"Your Christmas Mix" looks like a genre mix.

Each user's `seasonal` setting decides:

| `seasonal` | Seasonal mixes | Seasonal songs in everyday mixes |
| --- | --- | --- |
| `in_season` (default) | only in the season's window | never, for kept-out seasons |
| `always` | all year | allowed (`seasonal_songs: "include"` on generate and mood-mix) |
| `off` | never (existing ones are deleted) | never, for kept-out seasons |

## Troubleshooting

All plugin log lines start with `nomarr:`. Raise `Plugins.LogLevel` to `debug`
for more detail.

| Log says | Cause |
| --- | --- |
| `host "…" is not allowed` / `dial to private/loopback address … blocked` | `nomarr_url`'s host is not in the build's `NOMARR_HOSTS`, or the LAN build lacks the network's CIDR. Rebuild. |
| `redirected, most likely to a Cloudflare Access login` | Nomarr is behind Access and the service token is missing or wrong; on enrolment, `/enroll` has no Access bypass. |
| `enrolment refused` | The code is unknown, used or expired. Create a new one. |
| `not enrolled` | No credentials stored yet: enter an enrolment code. |
| `Nomarr rejected the credential` | The client was revoked in Nomarr. Enter a new code. |
| `nomarr_url changed since enrolment` | The credential is only sent to the Nomarr that issued it. Enter a new code from the new Nomarr. |
| `HTTP 429` on enrolment | Nomarr throttles enrolment attempts. Wait a minute; the next call retries. |
| `storing the credential failed` | The code was spent but the KV store refused the credential. Enter a new code. |
| `only … of its songs are in this library (min_songs …)` | Most of the playlist is not in this library; the old one is kept. |
| `matcher: no libraries configured for this plugin` | Grant the plugin library access. |
| `user … is not authorized for this plugin` | Grant the plugin that user. |
| `no play history in the last year` | No scrobbles for that user, or scrobble history is off. |

## Development

The Go source sits at the repository root, as in Navidrome's own plugins:
`config.go` (settings), `client.go` (HTTP to Nomarr),
`enrol.go` (enrolment), `instantmix.go`, `playlists.go`, `jobs.go` (the task
queue), `moodmix.go`, `genrecleanup.go`, `descriptors.go` (descriptor ↔
Navidrome types) and `main.go` (registration and schedule). Host calls go through package
variables (`sendFunc`, `matchFunc`, `scrobblesFunc`, `subsonicFunc`,
`configFunc`), so `main_test.go` runs on the host without Navidrome
(`make test`).

The API contract lives in Nomarr:
[`nomarr/interfaces/api/v1/navidrome_v1_if.py`](https://github.com/xiaden/nomarr/blob/develop/nomarr/interfaces/api/v1/navidrome_v1_if.py),
with its request and response models beside it. Change both repositories
together, and bump `version` in `manifest.json` (and `pluginVersion` in
`main.go`, sent as the User-Agent) with every plugin change.

The plugin lived in Nomarr's repository (`navidrome-plugin/`) until
2026-12-21; its history up to then was carried over.

## License

[GNU AGPL-3.0](LICENSE). Each package contains Navidrome's plugin kit, which is
GPL-3.0, so the plugin is licensed GPL-compatibly; Nomarr itself keeps its own
license.
