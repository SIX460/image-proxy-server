# Image-Proxy-Server

![banner](banner.png)

`Image-Proxy-Server` is a Go-based server that proxies image requests. Given an image URL, it fetches the image, hashes the URL with MD5 as a cache key, stores the image (either in-memory or on disk), and serves it back to the requester. If the image has already been requested, the server serves it straight from cache.

This server can handle requests from a variety of sources, including but not limited to `LuisaViaRoma`, and is designed to handle infinite pending/redirect requests efficiently. For example you can let your Discord monitor have always the images loaded :P

## Features

- **Disk or in-memory caching** — MD5 of the URL as the cache key
- **SSRF protection** — only `http`/`https` URLs are accepted and the proxy refuses to connect to loopback, private, link-local or otherwise internal addresses (can be disabled for local testing)
- **Bounded caches** — the in-memory cache is an LRU with a configurable item limit
- **Upstream hardening** — request timeouts, redirect limits, response size limits, and only successful (`2xx`) upstream responses are cached
- **Correct content types** — the upstream `Content-Type` is forwarded (falling back to byte sniffing) instead of hardcoding `image/jpeg`
- **Single-flight fetches** — concurrent requests for the same image trigger only one upstream download
- **Atomic disk writes** and graceful shutdown (`SIGINT`/`SIGTERM`)

## Installation

To install and run the Image-Proxy-Server, you'll need to have Go installed on your system. If you haven't installed Go yet, you can download it from the [official website](https://golang.org/dl/).

Once you have Go installed, clone this repository to your local machine:

```bash
git clone https://github.com/SIX460/image-proxy-server.git
cd image-proxy-server
```

Build a binary or run it directly:

```bash
go build -o image-proxy-server .
./image-proxy-server
# or simply
go run .
```

## Usage

To start the server with default settings, run:

```bash
go run main.go
```
By default, the server will start on port 3777 and will store images on disk in the `./img` directory.

To proxy an image request, simply send a GET request to the running server:
```bash
http://localhost:3777/proxy?url=https://images.lvrcdn.com/BigRetina77I/3FL/006_597aaf87-6887-49d6-892d-39bded9f3693.JPG
```
The format is as follows:
```bash
http://localhost:3777/proxy?url=<image_url>
```

A `GET /healthz` endpoint is also available for liveness checks.

### Command Line Flags

- `-in-memory`: If set to `true`, the server will store images in memory instead of writing them to disk.
  Example:
  ```bash
  go run main.go -in-memory=true
  ```
- `-port`: Allows you to specify the port number the server will listen on. The default port is `3777`.

  Example:
  ```bash
  go run main.go -port=8080
  ```
- `-cache-dir`: Directory used for the on-disk image cache. Defaults to `./img`.
- `-max-size`: Maximum size of a proxied image, in megabytes. Responses larger than this are rejected. Defaults to `25`.
- `-timeout`: Timeout in seconds for upstream requests. Defaults to `20`.
- `-max-memory-items`: Maximum number of images kept in the in-memory (LRU) cache. Defaults to `500`.
- `-allow-private-networks`: Disables SSRF protection and allows proxying to private/internal addresses. **For local testing only.** Defaults to `false`.

### Response headers

Responses include:

- `Content-Type` — the upstream content type (or a sniffed one if the upstream sent none)
- `Cache-Control: public, max-age=86400`
- `X-Proxy-Cache: HIT|MISS` — whether the response was served from cache

## Testing

```bash
go test ./...
```

## Contact

If you have any questions, suggestions, or just want to say hi, you can reach out to me on the following platforms:

- Twitter: [@glizzykingdreko](https://twitter.com/glizzykingdreko)
- Medium: [@glizzykingdreko](https://medium.com/@glizzykingdreko)
- Github: [@glizzykingdreko](https://github.com/glizzykingdreko)
- Mail: [send mail](mailto:glizzykingdreko@protonmail.com)

I look forward to hearing from you!

## License
This project is licensed under the MIT License. See the [LICENSE](/LICENSE) file for details.
