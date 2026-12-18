# Navidrome Discord Embed
A little utility I made to share music from my Navidrome library on Discord with proper audio embeds. Inspired by [FxTwitter](https://github.com/FixTweet/FxTwitter).

I made this for myself. I wanted to share a song from my library and have it be listenable directly on Discord. I'm putting it here in case anyone else finds it useful.

It takes an existing Navidrome public share and turns it into an embed with a native audio player, track information, artwork, and an accent color picked from the artwork. Albums and playlists also get a track listing, with one track playable at a time.
It try to show a regular embed without audio if the file is too large or the audio isn't available

![single](screenshot/osint.png)
![multiple](screenshot/mikuhop.png)

This uses Discord's native Open Graph audio support (og:audio), which was implemented back in October 2026, as confirmed by a Discord developer in [this discussion](https://github.com/discord/discord-api-docs/discussions/3262).

Btw I originally had this called musicembed, and Im too lazy to change the internal name so you have to deal with it.

Oh yeah I used an agent to do the migration from python to go (go version is much faster), I havent checked how nasty the code is, good luck o7.

## Installation

It's a single Go binary. I run mine inside an alpine container with 128MB of ram because it really doesnt need much (the entire container on idle takes 4.5MiB, 8MiB when if i spam the embed).

Download the binary from [Releases](../../releases), verify its checksum, and install it as `musicembed`:

```
install -m 755 musicembed /usr/local/bin/musicembed
```

Or build it yourself with Go 1.27.5 or newer, from the repository root:

```
CGO_ENABLED=0 go build -trimpath -o musicembed .
```

You'll need an existing Navidrome installation with public sharing enabled, a public HTTPS address for its shares, and a separate public HTTPS address for the embedder. Put musicembed behind your reverse proxy or tunnel.

There's no Docker image because I don't use Docker for this. It's just a standalone binary though, so feel free to make your own

For updating, just replace the binary with the new one, it should use the same config

### Configuration

Everything is configured through environment variables.

| Variable                | Default          | Description                                                                                                                 |
| ----------------------- | ---------------- | --------------------------------------------------------------------------------------------------------------------------- |
| `NAVIDROME_URL`         | fill this in     | Navidrome address. Can be a private LAN address                                                                             |
| `PUBLIC_URL`            | fill this in     | Public base URL of musicembed                                                                                               |
| `NAVIDROME_BROWSER_URL` | optional         | Public Navidrome base used for audio, artwork and browser redirects. Set this explicitly if the internal address is private |
| `LISTEN_ADDR`           | `127.0.0.1:8080` | Listening address. Use a LAN reachable bind address if your proxy is on another host                                        |
| `PROVIDER_NAME`         | `Navidrome`      | Label above the embed. Empty hides the custom label.                                                                        |
| `PROVIDER_URL`          | Empty            | Optional link for the provider label                                                                                        |
| `ACCENT_COLOR`          | `auto`           | `auto`, `none`, or a hex color                                                                                              |
| `LOG_LEVEL`             | `info`           | `debug`, `info`, `warn`, or `error`.                                                                                        |
| `RESOLVE_TIMEOUT`       | `5s`             | Overall resolution timeout (500ms to 30s). See the timeout note below.                                                      |
| `MAX_PREVIEW_AUDIO_MIB` | `32`             | Maximum known audio size for regular and track focused embeds (MiB)                                                         |
| `MAX_AUDIO_ONLY_MIB`    | `39`             | Maximum known audio size for audio only embeds (MiB)                                                                        |


There's also a [sample environment file](musicembed.env.example).

The audio size limits are there because Discord gets a bit unreliable with larger audio files. If the audio exceeds the configured limit, musicembed will try to show the embed without the player instead. Setting either limit to 0 disables that particular size check, 32MiB is a pretty conservative threshold but thats what worked for me

### Running as a service

On systemd based systems, create a dedicated non root `musicembed` user and group, copy the sample environment file to `/etc/musicembed/musicembed.env`, edit it, and keep it root owned with mode `600`. Install the included [systemd unit](musicembed.service) in `/etc/systemd/system/`, then run:

```
systemctl daemon-reload
systemctl enable --now musicembed
```

For Alpine, install `ca-certificates`, create the service user, and put your configuration in `/etc/conf.d/musicembed` with `export` before each variable assignment. Keep that file root owned with mode `600`.

```
addgroup -S musicembed
adduser -S -D -H -s /sbin/nologin -G musicembed musicembed
```

Create `/etc/init.d/musicembed`:

```
#!/sbin/openrc-run
command=/usr/local/bin/musicembed
command_user=musicembed:musicembed
supervisor=supervise-daemon
respawn_delay=5
respawn_max=5
respawn_period=60
output_logger="logger -t musicembed"
error_logger="logger -t musicembed"
depend() {
    need net
    use logger
}
```

```
chmod 755 /etc/init.d/musicembed
rc-service musicembed start
rc-update add musicembed default
```

Restart the service after changing the configuration. `/healthz` should return `ok` once it's running. Point your reverse proxy at the configured listening address.

For security reasons since this is a public facing thingy, I'd recommend keeping the service isolated, allowing incoming traffic only from the proxy and outgoing traffic only to Navidrome (and a trusted DNS resolver if needed). Don't cache its share responses at the reverse proxy or log full share URLs. Keep Navidrome itself up to date. And like just make sure all the configs are safe.

## Usage

Create a public share in Navidrome as usual, then replace the Navidrome base URL with the embedder's base URL.

```
https://music.example.com/share/abc123
              change to
https://embed.example.com/share/abc123
```

Paste that into Discord. If the share has multiple tracks, the first one plays by default. Append a number to pick a different track:

```
https://embed.example.com/share/abc123/3
```
That plays the third track in the share, not necessarily track 3 of the original album. You don't need properly numbered track tags for this to work. An out of range selection returns a 404 and no embed.

You can append a letter to the end of the share URL to change how the embed looks
- `/a`: Just the audio player
- `/n`: Regular embed without audio
- `/c`: Album information with a larger cover
- `/t`: Is for a share with multiple listing, shows the selected track only

The track number always goes before the layout suffix. If the audio check fails in a way that allows a fallback, `/a` shows the regular embed without audio instead

If an embed shows up without audio and you're not sure why, append `?debug` to the url
`https://embed.example.com/share/abc123/3/t?debug`

## A few things I ran into

**Large audio files**  Discord is rather inconsistent about what it will play inline. I've gotten files around 38 MiB to work but had smaller ones fail. Direct audio links also seem to behave differently from audio inside a rich embed. I eventually decided it was better to just omit the audio when the file is too large, since having an embed without audio is still better than having no embed at all. The limits are configurable if you find that different values work better for you

If you actually want to play a large file, the simplest workaround I've found is to create a transcoded share in Navidrome itself (feishin doesn't yet support this). MP3 at 320 kbps worked for me

**Multiple tracks**  I tried putting more than one audio player in an embed, but couldn't get Discord to display them. That's why the track selector exists. Longer track lists are shortened around the selected song so it doesn't disappear from the preview.

**The layout**  There's only so much you can do with Open Graph metadata. Discord decides the size of the player, how the artwork is placed, whether the title is clickable, and how things look on mobile.
I've tried Component Embeds, external link buttons, larger artwork, and a few other things, but most of them don't seem to coexist with the native audio player. Some of them work perfectly fine on their own, which is why there are separate layouts instead of trying to cram everything into one embed.

I could wrap the audio in a video to get around some of these limitations, but that kind of defeats the point of what I wanted to make in the first place.

**Artwork**  When sharing an artist or a playlist, Navidrome's share artwork doesn't necessarily match the song you're playing. musicembed now tries to use the selected track's artwork instead, and picks the accent color from that artwork. This requires Navidrome 0.62.0 or newer, if it can't retrieve the selected track's artwork, it'll try to use the original share artwork instead.

**Caching and slow previews**  I've had previews take around 30 seconds to appear. I haven't pinned down exactly why tho. I've also noticed that the first time someone plays a shared song, it can take a while to start playing. Once someone has played it though, other people can play it almost immediately
Discord seems to cache the actual audio as well as the embed. I've had previously played songs remain playable even after deleting the share in Navidrome, while trying to share another track from that same deleted share no longer works. I don't know how long Discord keeps the audio around

**A note on timeouts**  The overall resolution timeout is configurable, but each required upstream operation currently has a separate hardcoded two second cap. This includes the small request used to determine the audio format. If Navidrome is slow to respond, particularly on a cold transcode, this may result in a 504 even if you increase `RESOLVE_TIMEOUT`. The timeout itself is fine for me and idk if it needs to be changed, but if you encounter problems, maybe tinker with that.
If you're encountering this quite often, you can use `?debug` to see whether the audio probe is timing out.

**Compatibility**  Used it on navidrome 0.64.2 and 0.65.0. Older versions may still work, although selected track artwork requires at least 0.62.0
I tested MP3, FLAC, Ogg Vorbis, Opus and WAV, all worked. The M4A/AAC sample used in testing didn't play, dunno whats with that

When I initially made this, I wasn't even sure if Open Graph audio embeds were an intended feature because I couldn't find any documentation about them, turns out they are! There are still some quirks and limitations that I haven't figured out though.

## License

[MIT](LICENSE). Third-party license notices are in [THIRD-PARTY-NOTICES](THIRD-PARTY-NOTICES).
