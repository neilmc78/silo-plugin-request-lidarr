# Silo request router for Lidarr

A [Silo](https://github.com/Silo-Server/silo-server) plugin that sends approved
album requests to [Lidarr](https://lidarr.audio). Lidarr searches for the
album with its own quality profile and downloads it; Silo shows the download's
progress and completes the request once every track has a file.

- Albums only. Silo names an album by its MusicBrainz release group, the same
  ID Lidarr uses, and sends this plugin music requests only.
- A new artist is added with none of its other albums monitored, so one
  request downloads one album.
- An album Lidarr already has is monitored and searched for.

## Setup

1. Copy the API key from Lidarr's **Settings › General**.
2. In Silo, add a request server of type **Lidarr** under **Admin → Requests →
   Request settings**, with Lidarr's URL and the key, and run the connection
   test.
3. Optionally pick the root folder, quality profile and metadata profile for
   new artists.

## Development

```bash
make test
make build
```

Licensed under the AGPL-3.0-or-later.
