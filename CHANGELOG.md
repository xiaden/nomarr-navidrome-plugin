# Changelog

All notable changes to the plugin. Versions follow [Semantic Versioning](https://semver.org/);
before 1.0.0 a minor version may change behaviour.

## 0.18.2 (2026-12-29)

- A nightly run is no longer lost when Navidrome's job queue file was locked
  while the plugin started: the run makes the queue itself and carries on.
  Before, every run failed with `queue "nomarr-playlists" does not exist`
  until the plugin was restarted.
- A day counts as run only once its jobs are queued.

## 0.18.1 (2026-12-28)

- The enrolment code is masked in Navidrome's plugin settings, like a
  password. The README now says to clear it once the plugin has enrolled.

## 0.18.0 (2026-12-27)

- The schedule is a time, a time zone, daily or weekly, and a day for
  weekly (`pp_schedule_time`, `pp_time_zone`, `pp_frequency`, `pp_weekday`),
  replacing `pp_schedule_cron`. Navidrome's cron runs on the server's clock,
  UTC on most hosted servers, so `0 3 * * *` ran at 13:00 in Guam; the
  plugin now works out the local time and day itself, daylight saving
  included. Re-enter the time after upgrading: the old cron setting is
  ignored.
- On weekly, the other days still read the plays for the seasonal mixes
  only, so a holiday mix appears and goes with its window.

## 0.17.1 (2026-12-25)

- The plugin reports its own version again (0.17.0 still sent 0.16.1 in its
  User-Agent, so its GitHub release was refused). A test keeps manifest.json
  and the code in step.

## 0.17.0 (2026-12-25)

- Danceable Mix is gone: Nomarr 1.0 dropped the danceable mood (its
  mood-mix API now refuses it). The plugin never asks for it; a saved
  `moods` list that still names `danceable` just skips it, and each user's
  "Danceable Mix" written by the plugin is deleted once.

## 0.16.1 (2026-12-24)

- A season with no confirmed songs is not asked for (Nomarr now lists eight
  holidays, several of which can be in season at once).

## 0.16.0 (2026-12-24)

- Seasonal mixes (Nomarr #241): each user gets a season's mix ("Your
  Christmas Mix") inside the season's window, set in Nomarr, and the plugin
  deletes it when the window closes. Genre cleanup never deletes it.
- Per-user `seasonal` setting: `in_season` (default), `always` (mixes all
  year, seasonal songs allowed in everyday mixes) or `off`.

## 0.15.0 (2026-12-23)

- The standard package works with any Nomarr: the manifest allows any host
  (`requiredHosts: ["*"]`), and `make package` without `NOMARR_HOSTS` builds
  it. Pinned builds (`NOMARR_HOSTS=...`) still work.
- `nomarr_url` must be https unless Nomarr is on the local network.

## 0.14.0 (2026-12-23)

- Playlists the plugin writes carry the comment "Made by Nomarr from your
  listening; …". Only marked playlists (and, once, unmarked ones from before
  0.14.0 under the plugin's names) are updated or deleted, so a user's own
  playlist is never touched, and a user renamed in Navidrome keeps their
  playlists, renamed in place.
- The genre cleanup's one-time sweep no longer deletes a user's own
  "Your … Mix" made after 2026-12-24. A failed delete stays recorded and the
  cleanup is retried.
- `min_songs` also holds after library matching: a playlist with fewer songs
  in this library is left as it was.
- Played tracks and the mood history are kept in the KV store between jobs,
  so a heavy listener's jobs stay under Navidrome's 1 MB task payload.
- A retried last plays step no longer recounts the whole year.
- The credential is only sent to the Nomarr that issued it; a changed
  `nomarr_url` needs a new enrolment code.
- Enrolment fits Navidrome's 30 s call limit (10 s per attempt). A credential
  the KV store refuses to save is still used for that call, and the log says
  the code was spent.
- Usernames in `users` are de-duplicated case-insensitively; error text cut
  for the log never splits a character.

## 0.13.2 (2026-12-23)

- Built with Go 1.27.5.

## 0.13.1 (2026-12-22)

- Playlist names carry their owner ("Discover Weekly · alice"), renamed in
  place, keeping their ids.
- Generation sends the top 200 plays whatever their count.

## 0.13.0 (2026-12-22)

- Play counts are kept in the KV store between jobs.
- The agreed `/playlist/generate` request shape; played tracks without title
  or artist are left out; the mood history is capped at 5,000 entries.

## Earlier

0.4.0 to 0.12.1 (2026-12-17 to 2026-12-22) were developed inside the Nomarr
repository; see the git history.
