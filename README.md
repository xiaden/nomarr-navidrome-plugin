# Nomarr Navidrome plugin

A Navidrome WASM plugin that connects Navidrome to Nomarr's audio embeddings:

- **Instant Mix**: Nomarr's nearest-neighbour search over audio embeddings
  supplies the tracks.
- **Personal playlists**: on a schedule, each configured user's play history
  goes to Nomarr, and the playlists it returns are written to that user's
  account.

Tracks cross between the two as title/artist/album/duration descriptors, so
Nomarr and Navidrome only need to hold the same songs. They can run on
different machines, and Navidrome can be a hosted instance outside the LAN.

## Requirements

- Navidrome **0.64.2 or newer**: the plugin uses the matcher and
  scrobble-history host services. It is built against the 0.64.2 PDK and tested
  on 0.64.2 and 0.65.0. Scrobble history (`EnableScrobbleHistory`, on by
  default) is required for personal playlists.
- A Nomarr API key: the Nomarr web UI, **Settings → API Keys**.
- For building: Go 1.25 (the Makefile pins `GOTOOLCHAIN=go1.25.5`), `make`,
  `jq`, `zip`.

## Build

The hosts the plugin may call are fixed in its manifest when you package it.
Navidrome refuses every other host, so each deployment gets its own build:

```bash
make test
# Nomarr reached by a public hostname (Navidrome outside the LAN):
make package NOMARR_HOSTS="nomarr.example.org" NAME=public
# Nomarr on the same Docker network as Navidrome:
make package NOMARR_HOSTS="nomarr 172.18.0.0/16" NAME=lan
```

`NOMARR_HOSTS` is a space-separated list of hostnames (`*.example.org` wildcards
work), IPs or CIDRs. Navidrome refuses private and loopback addresses unless an IP
or CIDR covering them is listed, so a LAN build also lists the Docker network's
subnet (`docker network inspect <net> --format '{{range .IPAM.Config}}{{.Subnet}}{{end}}'`).
`*` is rejected. The output is `dist/nomarr-NAME.ndp`, and `dist/` is not committed.

## Install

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
| `nomarr_api_key` | yes | Nomarr API key, sent as `Authorization: Bearer`. |
| `cf_access_client_id`, `cf_access_client_secret` | no | Cloudflare Access service token, for when Nomarr sits behind Access. Sent as `CF-Access-Client-Id` / `CF-Access-Client-Secret`. Set both or neither. |
| `backbone_id` | no | Embedding backbone for Instant Mix (default `effnet`). |
| `pp_enabled` | no | Turn scheduled personal playlists on. |
| `pp_schedule_cron` | no | When to generate them (default `0 3 * * *`). |
| `users` | for playlists | Users to generate playlists for (see below). |

### Reaching Nomarr from outside the LAN

The plugin sends Nomarr's bearer key with every request and never follows
redirects. A Cloudflare Access login redirect is therefore reported as one
("redirected, most likely to a Cloudflare Access login") and not mistaken for
an answer. With a service token configured, Access lets the request through and
Nomarr still checks the key. Use `https://` for any URL that leaves the LAN.

## Instant Mix

1. Navidrome asks the plugin for tracks similar to a seed track.
2. The plugin looks the seed up through the matcher (by id) to get its album,
   duration and track number, falling back to the title and artist Navidrome sent.
3. It POSTs the seed descriptor to `POST /api/v1/navidrome/similar-track`
   (one attempt, 30 s timeout to cover Nomarr's first search after a restart;
   Navidrome falls back to its
   other agents on error).
4. Nomarr's descriptors go back to Navidrome as song references. Navidrome's own
   matcher resolves them: fuzzy title + artist, ranked by album and duration.
   Tracks not in this library are dropped.

## Personal playlists

For each user in `users`, on every schedule run:

1. Count the user's scrobbles from the last 365 days (at most 50,000 per run)
   and keep the 200 most played tracks.
2. Describe them through the matcher and send them as `top_plays` to
   `POST /api/v1/navidrome/playlist/generate`. Nomarr resolves each descriptor
   to its own track and drops the ones it cannot place. The call uses a 120 s
   timeout and up to 3 attempts on network errors and 429/502/503/504.
3. Match each returned playlist against the library as that user, so only
   tracks they can see are used.
4. Write it with Subsonic `createPlaylist` as that user. A playlist the user
   already owns with the same name has its tracks replaced; another user's
   playlist with that name is never touched.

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
| `enabled_types` | Nomarr's config | Any of `familiar`, `discovery`, `hidden_gems`, `universal`, `genre`. |
| `max_songs` | Nomarr's config (50) | Most tracks per playlist. |
| `min_songs` | Nomarr's config (10) | Nomarr skips playlists with fewer tracks. |
| `max_genre_playlists` | Nomarr's config (5) | 1-25. |

Playlist names come from Nomarr (e.g. "Discover Weekly", "Your Rock Mix").

## Troubleshooting

All plugin log lines start with `nomarr:`. Raise `Plugins.LogLevel` to `debug`
for more detail.

| Log says | Cause |
| --- | --- |
| `host "…" is not allowed` / `dial to private/loopback address … blocked` | `nomarr_url`'s host is not in the build's `NOMARR_HOSTS`, or the LAN build lacks the network's CIDR. Rebuild. |
| `redirected, most likely to a Cloudflare Access login` | Nomarr is behind Access and the service token is missing or wrong. |
| `Nomarr rejected the API key` | Wrong `nomarr_api_key`. |
| `matcher: no libraries configured for this plugin` | Grant the plugin library access. |
| `user … is not authorized for this plugin` | Grant the plugin that user. |
| `no play history in the last year` | No scrobbles for that user, or scrobble history is off. |

## Development

The source is `src/`: `config.go` (settings), `client.go` (HTTP to Nomarr),
`instantmix.go`, `playlists.go`, `descriptors.go` (descriptor ↔ Navidrome
types) and `main.go` (registration and schedule). Host calls go through package
variables (`sendFunc`, `matchFunc`, `scrobblesFunc`, `subsonicFunc`,
`configFunc`), so `main_test.go` runs on the host without Navidrome. The API
contract is `nomarr/interfaces/api/v1/navidrome_v1_if.py`. Change both sides
together.

## License

Same as Nomarr.
