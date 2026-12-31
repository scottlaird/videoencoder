# videoencoder

`videoencoder` helps re-encode video files for streaming over HTTP.  It
reads one or two source video files, optionally analyzes them for
optimal compressibility, and then generates a set of streamable `.mp4`
files at various resolutions with various codecs, along with DASH and
HLS manifests so common web-video players can stream directly over
HTTP with no special server support.

When encoding, `videoencoder` produces a mix of H.264, H.265, and AV1
encodings at common resolutions from 480p up to the original source
resolution.  By default, H.264 is only encoded up to 1080p, H.265 is
encoded up to 4K, and AV1 is encoded up to 8K; these can be overridden
via config file.

Features:

- Support for combined DASH and HLS output, so nearly any modern
  web-based video player can play encoded videos.
- Support for up to 8K video output.
- Incremental rebuild support.  `videoencoder` will only
  rebuild/recompress files that have changed.  For example, if you
  change the compression settings for H.265 files, then only the H.265
  outputs will be regenerated, saving encoding time.
- Mixed HDR/SDR support.  `videoencoder` can take distinct input files
  with an SDR and an HDR encoding of the same video and produce a
  DASH/HLS output that players can use to play either based on the
  viewer's hardware capabilities.
- Automatic video quality tuning.  `videoencoder tune` will analyze
  snippets of videos and evaluate how well each codec compresses each
  video at different resolutions.  It will then tune the encoders'
  quality slider to meet a specified VMAF quality level.  This lets
  you produce low-bitrate videos with consistent quality with less
  manual work.
- Thumbnail support.  `videoencoder` will automatically generate
  seekable thumbnail images for the output streams, giving a better UX
  in players that understand DASH or HLS thumbnails.
- Poster image support.  `videoencoder` will produce JPG, AVIF, and
  WebP images showing a specified frame of the video, for use as
  posters or thumbnails in index pages.  The poster images are
  produced at multiple resolutions, optionally with HDR gain maps, and
  JSON metadata is provided for HTML image `srcset` support.
- S3 upload.  `videoencoder publish` can optionally push streaming
  output files directly into a specified S3 (or S3-compatible) bucket,
  in addition to writing to local directories.
- Support for hierarchical configuration.  You can create a directory
  tree full of video files with a top-level configuration file plus
  per-video override configs, and then `videoencoder` can render new
  videos and re-render existing videos as needed.
- A benchmark tool, `encbench`, that can be used to benchmark encoder
  settings, measuring encode time, output quality, and file size
  across multiple input videos automatically.  This uses the same
  basic logic as `videoencoder tune`.

## Why?

I've had *terrible* luck getting YouTube, Facebook, Reddit, etc, to
actually play back my video content the way that I want it to look.
YouTube is really inconsistent with HDR support and over-compresses a
lot of videos.  Facebook noise-reduces videos so heavily that pictures
of the night sky can lose their stars, and then it compresses
everything down to very low bitrates, leaving everything blurry.
Slack can stream videos, even in HDR, but it clamps maximum
brightness so low that it breaks HDR.  They all make their own
decisions around video compression that don't really fit what I want.
Sometimes that's fine, and sometimes I'm *really* unhappy with the
results.

It's not actually very difficult to stream video yourself these days.
There are many open-source tools that will handle the difficult client
side of things, but actually turning a high-quality source video into
something that web players can handle is sort of a black art.
`videoencoder` aims to simplify that as much as possible.

See [this blog post from
2025](https://scottstuff.net/posts/2025/03/18/video-encoding-101/) for
a walkthrough.

## Requirements

- Go 1.27 or later, to build.
- `ffmpeg` and `ffprobe`. You need a build with libx264, libx265 and
  libsvtav1 for the default encoders, and libvmaf for
  `videoencoder tune` and encbench.
- [Shaka Packager](https://github.com/shaka-project/shaka-packager),
  installed in your path as `packager`.
- Optionally, `avifgainmaputil` from
  [libavif](https://github.com/AOMediaCodec/libavif)
  (`brew install libavif`), for gain-mapped AVIF posters of HDR
  videos. Gain-mapped JPEGs need nothing extra.

## Installation

```
go install github.com/scottlaird/videoencoder/cmd/videoencoder@latest
go install github.com/scottlaird/videoencoder/cmd/encbench@latest
```

Or, from a checkout, `go install ./cmd/...`.

## Quick start

To encode one file with the built-in defaults:

```
videoencoder clip.mov
```

This writes renditions to `transcodes/clip/` and the stream to
`stream/clip/`, both next to `clip.mov`. To keep the settings with the
video, put them in a sidecar file named `clip.video.yaml`:

```yaml
# clip.video.yaml
sources:
  sdr: clip.mov
```

Then `videoencoder clip.video.yaml`, or just `videoencoder` in that
directory, renders it. Usually you'll want to tune the quality
settings for the video first, as described in
[Tuning quality](#tuning-quality).

## Output

For each video, videoencoder makes:

- **Renditions.** One per rung of the resolution ladder, for each
  source. The default ladder is H.264 up to 1080p, H.265 up to 4K
  and AV1 up to 8K, but never above the source's resolution.
- **Audio.** Encoded once from the first source.
- **Manifests.** `dash.mpd` and `hls.m3u8`, which list every rendition.
  With both an SDR and an HDR source, one stream carries both, and the
  player picks whichever the display supports.
- **Posters.** Still frames taken at `poster.offset`, in several
  widths and formats, listed in `poster.json`.
  - When there's an HDR source, there are also gain-mapped JPEG and
    AVIF posters, which HDR displays show brighter.
  - The best poster at each width is also copied to a fixed name,
    `poster-<width>.<format>`, and the full-resolution one to
    `poster.<format>`.
- **Seek thumbnails.** Tiled JPEGs, listed in a `thumbnails.vtt` track
  and added to both manifests.

Media files are named after what they are and a hash of their source
and settings, such as `av1-2160.hdr.7c3e1a09bd.mp4`. Changing one
rendition's settings produces one new file and leaves every other
file, and its name, alone. This makes CDN caching easier.

### Files

With `output: files`, a video becomes one file per rendition instead,
for things that play files rather than streams, such as a HyperDeck or
Plex. There's no packaging, no posters (unless `library` asks for
them) or thumbnails, and no separate audio: each file carries the source's audio, encoded with its
encoder's `audio_args` (`[-c:a, aac, -b:a, 192k]` if unset). Keyframes
aren't forced at segment boundaries, since a file isn't segmented.

```yaml
output: files
streamdir: Hyperdeck            # shared by every video in the tree
encoders:
  hd:
    codec: libx264
    quality_flag: -crf
    quality: 23
    args: [-profile:v, main, -level, "4.0", -r, "60", -maxrate, 16M, -bufsize, 32M, -pix_fmt, yuv420p]
  dnxhr:
    codec: dnxhd
    quality_flag: -b:v
    quality: 115000000
    args: [-profile:v, dnxhr_hq, -r, "60", -pix_fmt, yuv422p]
    audio_args: [-c:a, pcm_s16le]
renditions:
  hd: {encoder: hd, height: 1080, file: "{name}.HD.mov"}
  dnxhr: {encoder: dnxhr, height: 1080, file: "{name}.DNXHD.mov"}
```

A rendition's `file` is its name under `streamdir`, and its extension
picks the container. `{name}`, `{name_year}` (the name and year, as
`hike (2026)`, or just the name without a date), `{rendition}`,
`{source}`, `{tone}` (`SDR` or `HDR`), `{height}` and `{resolution}`
(such as `1080p`, `4K` or `8K`) are filled in; unset, it's `{name}.{rendition}.mp4`. Two
encodes can't share a file, so a video with several sources needs
`{source}` or `{tone}` in it. Encodes are still built in `outdir` under hashed
names, and each file in `streamdir` is a hard link to its encode (or a
copy, across filesystems). So renaming a file moves it without
encoding again, and a file whose rendition is removed or renamed is
deleted. Publishing copies the files as it copies a stream. In a
pipeline, a file is a slot: stages that make the same file compete for
it, and the preferred stage's encode wins. `keep: all` is for streams
only.

### Plex

Plex shows a folder with several files as one item with several
versions, so a video's SDR and HDR files belong in one folder of its
own. `library` adds what Plex needs to show it well:

```yaml
source_dir: ../../Backgrounds
output: files
outdir: transcodes
streamdir: files
library: {nfo: true, artwork: true}
metadata: {director: Your Name}  # for every video
encoders:
  h264: null
  h265: null
  av1: null
  uhd:
    codec: libx265
    args: [-preset, fast, -pix_fmt, yuv420p10le, -tag:v, hvc1]
renditions:
  uhd:
    encoder: uhd
    height: 2160
    quality: 20
    hdr: {quality: 14}
    file: "{name_year}/{name_year} - {tone}.mp4"
  uhd8k:                       # only made from sources taller than 4K
    encoder: uhd
    height: 4320
    quality: 20
    hdr: {quality: 14}
    file: "{name_year}/{name_year} - {resolution} {tone}.mp4"
```

```
files/20261221-canyon1 (2026)/
  20261221-canyon1 (2026) - HDR.mp4
  20261221-canyon1 (2026) - HDR.jpg
  20261221-canyon1 (2026) - SDR.mp4
  20261221-canyon1 (2026) - SDR.jpg
  background.jpg
  movie.nfo
  poster.jpg
```

- **Which version plays.** Plex tends to pick the one with the highest
  bitrate, so give HDR a better `quality` than SDR. videoencoder warns
  if a video's HDR file still comes out no larger.
- **Images.** They're SDR, taken at `poster.offset` from the SDR source,
  or tone-mapped if there's only an HDR one. Each file has a poster,
  since otherwise Plex may use a washed-out frame of an HDR file.
- **Metadata.** The title and date come from a name such as
  `20261221-canyon1`. For more, put a `metadata.yaml` in the source
  folder. Changing it rewrites the NFOs without encoding anything:

  ```yaml
  20261221-canyon1:
    title: Canyon in the snow
    tagline: A quiet morning
    plot: Snow falling into the canyon.
    tags: [canyon, snow]
    country: US
    state: New Mexico
    county: Sandoval
    place: Jemez Mountains
    season: winter  # winter, spring, summer or fall
  frogs: {date: 2025-06-01}
  ```

  A video's `metadata` can also go in its config, like any setting.
  Tags are written as both `<genre>`, which Plex shows, and `<tag>`.
  Plex has no fields for a state, county or season, so those are added
  to the tags as `New Mexico`, `Sandoval County` and `Winter`. The
  country has its own field, and the whole location ends the plot.

## Commands

```
videoencoder [flags] [dir | name.video.yaml | media files ...]
videoencoder plan    [flags] [same]
videoencoder tune    [flags] [same]
videoencoder publish [flags] [same]
videoencoder help    [command]
```

- **`videoencoder`** renders. Given a directory, which defaults to the
  current one, it renders every video defined beneath it. If one fails,
  it goes on to the rest, and fails at the end. Given
  sidecars, it renders those videos. Given media files, it makes a
  one-off video from them, named after the first file.
- **`videoencoder plan`** renders nothing. It prints each video's
  merged configuration, with a comment on each value saying which file
  it came from. It then lists every output and whether it would be
  rebuilt and why: new, source changed, settings changed, or output
  missing.
- **`videoencoder tune`** picks quality settings for each video and
  writes them into its sidecar. See [Tuning quality](#tuning-quality).
- **`videoencoder publish`** copies finished streams to their publish
  targets without rendering.
- **`videoencoder help`** lists the commands, and `videoencoder help
  tune` (or `videoencoder tune --help`) shows one command's flags.

While it works, everything but `plan` shows its progress. In a
terminal, the screen splits into the videos (finished ones with their
times, the current one's elapsed time, and those to come), the tasks of
the current video (each rendition's encode or tune search, with its
latest trial, and the steps after), and the end of the log. Ctrl-C
stops the run. When it ends, it prints each video's time and outcome,
and saves the full log under your cache directory
(`~/Library/Caches/videoencoder/logs` on macOS, `~/.cache/...` on
Linux), keeping the last 50. Without a terminal, or with `--tui=off`,
it logs each video's place in the run (`n=3/15`) and how long it took.

Each command takes only the flags that apply to it, and rejects the
rest, so `tune --prune` is an error instead of being ignored. Flags:

| Flag | Meaning |
|:--|:--|
| `--config FILE` | Global config file (default `~/.config/videoencoder/config.yaml`) |
| `--rebuild GLOB` | Rebuild matching outputs even if they're up to date: `'*'`, `'av1-*'`, `sdr/h264-1080`, `audio`, `'poster/*'` |
| `--only GLOB` | Build only matching outputs, matched as `--rebuild` matches them, and stop: no packaging, pruning or publishing. For checking one rendition, such as `hdr/av1-2160`, after a change that leaves many stale. The next full render updates the stream. Works with `plan` too. |
| `--outdir DIR` | Override `outdir` |
| `--streamdir DIR` | Override `streamdir` |
| `--thumbnails=false` | Skip seek thumbnails |
| `--to a,b` | Publish to these targets instead of `publish.to` |
| `--publish=false` | Don't publish after rendering |
| `--prune` | When publishing, delete objects that are no longer part of the stream |
| `--jobs N` | Override `tune.jobs`: how many anchor searches `tune` runs at once |
| `--tui MODE` | Show progress in a terminal UI: `auto` (the default) when stderr is a terminal and `$TERM` isn't `dumb`, `on`, or `off` for plain logs |

## Configuration

Settings are YAML. The full default configuration, with comments, is
[`internal/config/default.yaml`](internal/config/default.yaml).

### Where settings come from

Settings are merged from these layers, lowest priority first:

1. The built-in defaults.
2. `~/.config/videoencoder/config.yaml`, or the file given with
   `--config`.
3. Every `videoencoder.yaml` from `/` down to the video's directory,
   shallowest first. A file applies to every video at or below its
   directory.
4. The video's entry under `videos:` in its own directory's
   `videoencoder.yaml`, if it has one.
5. The video's sidecar, `<name>.video.yaml`.
6. Flags on the command line.

Maps merge key by key, and everything else replaces what's below it.
`sources`, `presets`, `encoders`, `renditions`, `videos` and
`publish.targets` are maps keyed by name, so a layer can change a single rendition without
repeating the rest, or remove one with `null`. Anywhere else, `null`
does nothing. A section left empty, such as `tune:` with its contents
commented out, keeps the settings it would have inherited.

Unknown keys are an error, so a typo fails instead of being ignored.

Relative paths are relative to the directory of the video they belong
to, and `{name}` in a path is the video's name.

### Logical paths

When the same storage is mounted in different places on different
machines, the global config can name each tree as a logical root:

```yaml
# ~/.config/videoencoder/config.yaml on a Linux host
paths:
  webvideo: /space/photography/Videos/webvideo
  backgrounds: /space/photography/Videos/Backgrounds
```

```yaml
# the same file on a Mac
paths:
  webvideo: /Volumes/photography/Videos/webvideo
  backgrounds: /Volumes/photography/Videos/Backgrounds
```

Then `videoencoder webvideo:2026/20261101-foo` works on either one,
and `plan` shows each video's logical directory next to its real one.
A root name is lowercase letters, digits, `-` and `_`, starting with a
letter. When roots nest, a path is named by the deepest one. `paths:`
is read only from the global config, since it describes the host,
not the videos; in a `videoencoder.yaml` or sidecar it's an error.

### A source library

One way to organize videos is a directory per video, with shared
settings at the top:

```
webvideo/
  source/
    videoencoder.yaml          # settings for every video below
    20261025-snow2/
      20261025-snow2.mov
      20261025-snow2.video.yaml
  transcodes/                  # renditions, safe to delete
  stream/                      # finished streams, safe to delete
```

```yaml
# source/videoencoder.yaml
outdir: ../../transcodes/{name}
streamdir: ../../stream/{name}
publish:
  to: [web]
  targets:
    web: {s3: {bucket: video, prefix: "{name}/"}}
```

```yaml
# source/20261025-snow2/20261025-snow2.video.yaml
sources:
  sdr: 20261025-snow2.mov
poster: {offset: 12.5s}
renditions:
  h264-480: null               # not for this one
  av1-2160: {quality: 30}      # only this rendition re-encodes
```

Running `videoencoder` in `source/` renders every video in the
library. Videos can also be defined without a sidecar, as entries
under `videos:` in a `videoencoder.yaml`:

```yaml
videos:
  hike:
    sources: {hdr: hike-hdr.mov, sdr: hike-sdr.mov}
```

### A folder of videos

To transform a whole folder with no config per video, name it as the
`source_dir` of a `videoencoder.yaml`. Every video file directly in it
(`.mov`, `.mp4`, `.m4v`, `.mkv` or `.mxf`) is then a video, encoded
with that file's settings. A folder can be the `source_dir` of several
configs, one for each kind of output:

```
Videos/
  Backgrounds/                 # sources, left untouched
    20261221-canyon1.mov
    20261221-canyon1-hdr.mov
  encodes/
    hyperdeck/videoencoder.yaml
    plex/videoencoder.yaml
```

```yaml
# encodes/hyperdeck/videoencoder.yaml
source_dir: ../../Backgrounds
output: files
outdir: transcodes
streamdir: files
encoders:
  h264: null
  h265: null
  av1: null
  hd:
    codec: libx264
    quality: 23
    args: [-profile:v, main, -level, "4.0", -r, "60", -maxrate, 16M, -bufsize, 32M, -pix_fmt, yuv420p]
    sdr_only: true             # tone-map a video that's only in HDR...
    # tone_map: false          # ...or skip it
renditions:
  hd: {encoder: hd, height: 1080, file: "{name}.HD.mov"}
```

`videoencoder encodes/hyperdeck` renders whatever is new or changed.

- **Names.** `foo.mov`, `foo-hdr.mov` and `foo-hdr-8k.mov` are versions
  of one video, `foo`, with sources labeled `main`, `hdr` and `hdr-8k`.
  The suffixes that mark a version are `-sdr`, `-hdr`, `-1080p`, `-4k`,
  `-6k` and `-8k`, in any order; `source_suffixes` replaces the list.
  With any other ending, such as `foo-fast.mov`, it's another video.
  Whether a source is HDR, and its size, depend on its contents, not
  its name.
- **Paths.** The video belongs to the config's directory, so `outdir`,
  `streamdir`, locks and any `foo.video.yaml` for one video's settings
  are relative to that, and nothing is written in the source folder.
- **Skipped files.** A video changed in the last two minutes, or
  still growing, is being exported, so it's left for the next run. So is one with two files
  for the same source, such as `foo.mov` and `foo.mp4`. Both are logged.
- **Sizes.** With several SDR sources, or several HDR ones, each
  rendition is made from the smallest that's at least its height, or the
  largest if none is.
- **HDR-only videos.** Tone-mapping is slow, above all at 8K, and rarely
  looks as good as an SDR export. `tone_map: false` in the encoder
  [skips them](#sdr-and-hdr) until there's an SDR version.
- **Deleted sources.** Outputs of a source that's gone are kept.

### Settings

| Key | Meaning |
|:--|:--|
| `sources` | Source files by label, such as `sdr` and `hdr`. Sources are encoded in label order, and the first supplies the audio and poster. |
| `source_dir` | Only in a `videoencoder.yaml`: a folder whose files are each a video; see [A folder of videos](#a-folder-of-videos). |
| `source_suffixes` | Beside a `source_dir`: the endings that mark a file as a version of another, default `[sdr, hdr, 1080p, 4k, 6k, 8k]`. |
| `outdir` | Where renditions and the video's state file go. Default `transcodes/{name}`. |
| `streamdir` | Where the finished stream goes, or a files output's files. Default `stream/{name}`. |
| `output` | `stream` (the default) or `files`; see [Files](#files). |
| `copy_sources` | Copy each source file into the stream under its own name, so it's published with the renditions. For sharing originals, such as test clips people can re-encode. Unchanged copies aren't redone. A files output with `copy_sources` may have no renditions at all. Default `false`. |
| `segment_duration` | The length of the stream's segments, default `5s`. Every rendition gets a keyframe at each segment boundary, so players can switch between renditions and codecs cleanly. |
| `presets` | Named encoder settings that encoders can start from, described below. |
| `encoders` | The ladder's encoder slots by name, described below. |
| `renditions` | The ladder, described below. |
| `tune` | How `videoencoder tune` works: `target_vmaf` (default 95), `ranges` (`[{start: 0s, duration: 8s}]`), `anchors` (2), `jobs` (anchor searches run at once; default 0, one per eight CPU threads), `vmaf_model` and `vmaf_model_2160`, and `hdr` with HDR renditions' `target_vmaf`, `vmaf_model` and `vmaf_model_2160` (see below). |
| `metadata` | What the video is: `title`, `date`, `tagline`, `plot`, `tags`, `country`, `state`, `county`, `place`, `season`, `director` and `credits`; see [Plex](#plex). |
| `library` | For a files output with a folder per video, `nfo` and `artwork` add what media servers use; see [Plex](#plex). |
| `poster` | `offset`, `widths`, `formats` (`avif`, `jpg`, `webp`), `gainmap_formats`, and `hdr` for plain PQ HDR posters. |
| `thumbnails` | `enabled`, `interval` in seconds, `height`, and `columns` × `rows` per tile. |
| `publish` | `to` and `targets`; see [Publishing](#publishing). |

An encoder is one slot of the ladder, which renditions name. The
defaults are `h264`, `h265` and `av1`, and each starts from a preset:

```yaml
encoders:
  h264: {preset: x264-faster}
  h265: {preset: x265-faster}
  av1:  {preset: svtav1-p5}
```

A preset is an ffmpeg encoder with its fixed options:

```yaml
presets:
  x264-faster:
    codec: libx264
    quality: 18         # for renditions that don't set their own
    args: [-preset, faster, -pix_fmt, yuv420p, -profile:v, high]
    cap_bitrate: true   # pass each rendition's bitrate as -b:v, with -maxrate and -bufsize at 1.5x
    sdr_only: true      # never make HDR H.264
```

The built-in presets are `x264-faster`, `x265-faster`, `svtav1-p5`, and
Apple's hardware encoders, `hevc-videotoolbox` and
`h264-videotoolbox`. An encoder's own fields replace its preset's, so
switching H.265 to VideoToolbox and making no H.264 at all is just:

```yaml
encoders:
  h264: null
  h265: {preset: hevc-videotoolbox}
```

Deleting an encoder with `null` deletes its renditions too. To add an
option without repeating the preset's `args`, use `extra_args`, which
follow them and `gop_args`:

```yaml
encoders:
  h265: {extra_args: [-x265-params, aq-mode=3]}
```

An encoder or preset can set every field itself, with no preset:
`codec`, `quality_flag`, `quality`, `quality_scale`, `args`, `gop_args`,
`extra_args`, `cap_bitrate`, `sdr_only`, `tone_map` and `hwdecode`. For codecs videoencoder
knows (x264, x265, SVT-AV1, libaom, rav1e, NVENC and VideoToolbox),
`quality_flag` and `quality` default to the codec's usual flag and a
typical value.

`hwdecode` decodes and scales on the GPU as well as encoding there, so
frames never pass through main memory. That's often what limits a
hardware encoder, above all with 8K sources:

```yaml
encoders:
  h265:
    codec: hevc_qsv
    quality: 22
    args: [-qsv_device, "{device}", -preset, medium, -pix_fmt, p010le, -profile:v, main10]
    hwdecode:
      input_args: [-hwaccel, qsv, -hwaccel_output_format, qsv]  # before -i
      filter: "vpp_qsv=w={width}:h={height}:format=p010"        # instead of the software scaler
```

It applies to sources in the codecs GPUs commonly decode: `av1`,
`h264`, `hevc` and `vp9`, or the ones listed in `codecs`. Other sources,
such as ProRes, and HDR ones being tone-mapped to SDR, are decoded on
the CPU as usual. `filter` sets the pixel format, so the encoder's
`-pix_fmt` is used only for sources decoded on the CPU. What a GPU
decodes also depends on its generation: Intel's Arc GPUs decode 4:2:2
H.265, but NVIDIA's before the 50 series don't, and an encode of such a
source fails there. Renditions decoded in different ways run as separate
ffmpeg processes. Adding `hwdecode` to an encoder changes its command,
so its renditions of those sources are encoded again.

`quality_scale` sets the range tune searches the quality setting over,
replacing the codec's: `min`, `max`, `step`, `scale` (`linear` or
`log`) and `higher_is_better`. It's needed for any other setting, such
as `-b:v` for encoders that do better with VBR than with their
constant-quality mode, like Intel's QSV encoders on some cards. A log
scale steps by a ratio, so a `step` of 0.05 is about 5% a step.
`linked` flags follow the setting, at the setting times their
`factor`, in renders as well as in tune's trials:

```yaml
encoders:
  h265:
    codec: hevc_qsv
    quality_flag: -b:v
    quality: 3000000        # renditions' starting point, in bits per second
    cap_bitrate: false      # -b:v is already the setting
    args: [-preset, slower, -pix_fmt, p010le]
    quality_scale:
      min: 100000
      max: 50000000
      step: 0.05
      scale: log
      higher_is_better: true
      linked:
        - {flag: -maxrate, factor: 2}
        - {flag: -bufsize, factor: 2}
```

Tune then finds each rendition's lowest bitrate on that scale that
reaches its target, and interpolates the others in log bitrate.

Pixel formats should be explicit, since encoders otherwise keep the
source's, and 4:2:2 or 10-bit H.264 plays almost nowhere. Without
`cap_bitrate`, a rendition's bitrate is just a label in the manifest.

Players can only switch renditions at a segment boundary, and
packager can only start a segment at a keyframe. So every encode is
given `-force_key_frames` at each multiple of `segment_duration`, and
`gop_args` caps the encoder's own keyframe interval at one segment, with
`{gop}` replaced by the number of frames in a segment at the source's
frame rate (rounded up). Every built-in preset uses `-g {gop}`. x265's
also adds `-flags +cgop`: its GOPs are open by default, which makes its
forced keyframes CRA frames, not IDR, so a segment's first frames
could depend on the one before it. An encoder without `gop_args` still
gets the forced keyframes. Before this setting existed, each encoder
used its own default interval, and on a 24 fps clip H.264, H.265 and
AV1 produced segments of 15, 10 and 7 seconds that never lined up.

Quality numbers only mean something to one codec: CRF 20 for x265 is
not `-q:v 20` for VideoToolbox, where higher numbers are better. So
when `videoencoder tune` writes a rendition's quality, it also writes
`tuned_for`, the codec it was tuned for. If the encoder later uses a
different codec, videoencoder refuses the old value and asks for a
new tune. Switching between presets of the same codec, such as two x265
speed presets, keeps the tuned values.

A rendition is one rung of the ladder:

```yaml
renditions:
  av1-1080:  {encoder: av1,  height: 1080, quality: 31, bitrate: 2M}
  h264-480-capped: {encoder: h264, height: 480, quality: 23, bitrate: 1.5M, tune: false}
```

- `quality` is the value passed with the encoder's `quality_flag`.
  Without one, the rendition takes its encoder's `quality`.
- `bitrate` takes an optional `k` or `M` suffix.
- `args` adds options for this rendition only.
- `target_vmaf` overrides `tune.target_vmaf` for this rendition.
- `hdr` holds `quality`, `bitrate` and `target_vmaf` for the
  rendition's HDR encodes, in place of the ones above (see
  [SDR and HDR](#sdr-and-hdr)).
- `tune: false` keeps tune from changing it.
- `quality_from` and `quality_offset` take the quality from another
  rendition of the same encoder, plus an offset, in place of
  `quality`. The reference can be set in any layer, so this works in a
  project file for a rendition that only the defaults define:

  ```yaml
  renditions:
    av1-3240: {quality_from: av1-2160, quality_offset: 2}
    av1-4320: {quality_from: av1-2160, quality_offset: 4}
  ```

  It's worked out after all the layers are merged, so it follows the
  value tune writes for `av1-2160`, and `plan` shows the result with a
  comment like `# av1-2160 + 2`. Chains are allowed. A later layer can
  turn it off with `quality_from: ""`. If the reference has an
  `hdr.quality`, the HDR quality follows it with the same offset. The
  bitrate isn't derived, so set a cap by hand.

The width follows the source's aspect ratio. Renditions taller than
the source are dropped. The exception is an encoder whose renditions
all fall short of the source: that encoder's next taller rendition is
made at the source's own resolution.

### SDR and HDR

videoencoder handles SDR and HDR (PQ or HLG) sources without extra
settings. To make a stream that carries both, list both sources, or
run `videoencoder hdr.mov sdr.mov`. They should be the same length,
and ideally the same resolution. Each is encoded separately, and both
go into the same manifests.

An encoder with `sdr_only: true` encodes only the SDR source. If the
video has only an HDR source, that encoder gets a tone-mapped copy of
it instead.

Add `tone_map: false` to make nothing from an HDR-only video. If that
leaves it with no renditions, the whole video is skipped, with no
error, and anything an earlier render made for it is deleted. A copy
that mirrors `streamdir` then deletes it at the other end too. To
tone-map one video anyway, set it in that video's `foo.video.yaml`:

```yaml
encoders:
  hd: {tone_map: true}
```

HDR needs fewer bits than SDR at the same quality setting: AV1 at the
same CRF made HDR files about two-thirds the size of SDR ones, at a
slightly lower score. So each rendition's HDR encodes can have their
own settings under `hdr`, and any left unset follow the SDR ones:

```yaml
renditions:
  av1-1080: {quality: 32, hdr: {quality: 27}}
```

Tune writes `hdr.quality` itself (see [Tuning quality](#tuning-quality)).

## Rebuilding

An output is up to date when a file with its key in the name exists.
The key is a hash of everything that went into the output except the
input's path. So:

- Changing a rendition's settings rebuilds only that rendition.
- Re-exporting a source rebuilds everything made from it.
- Moving or renaming a source rebuilds nothing.

Upgrading ffmpeg doesn't count as a change, so use `--rebuild '*'` if
you want to re-encode everything with a new version.

Outputs are written under a `.partial-<host>-<pid>` name, such as
`h264-1080.main.7c3e1a09bd.partial-render1-4182.mp4`, and renamed when
they're complete, so an interrupted run never leaves a truncated file
that looks finished. The host and process in the name keep two
machines building the same output on shared storage from writing the
same file. A later run on the same host deletes partials left by its
own killed runs, and leaves other hosts' alone.

While a video is rendered, tuned or published, a lock file,
`.<name>.videoencoder.lock` next to its config, keeps any other run,
on this host or another sharing the storage, off it. A second run
fails with who holds the lock. The holder touches the file every 30
seconds; a lock untouched for 3 minutes, or whose holder was on this
host and has exited, is taken over. `plan` doesn't lock. On a
cluster, the lock names the goal holding it, and a second goal for
the same video fails saying to `videoencoder cancel` that goal: the
master runs every goal, so its process is never gone, and removing
the lock by hand would let both run at once.

The rest of the cleanup waits until the new stream is
complete: replaced and removed outputs are deleted then. Each video's
`<name>.state.json` in its `outdir` records what was built, so a
deletion only ever touches files that video made, and several videos
can share an `outdir` or `streamdir`.

Every stale rendition of a source is encoded in one ffmpeg process,
because decoding is often a large share of the cost. Seek thumbnails
get their own: ffmpeg reports no progress until every output has
written something, and the thumbnails write nothing until a tile is
full.

## Tuning quality

The default quality settings are a starting point. Footage differs
enormously in how hard it is to compress, so the setting that's
plenty for one clip falls well short for another.
`videoencoder tune` measures this for each video:

1. It cuts samples from the first SDR source, one for each of
   `tune.ranges` (`duration` from `start`), and the same from the
   first HDR source. A quality setting passes only if it reaches the
   target on every range, and the bitrate comes from the range that
   needed the most. To skip a title sequence without leaving it
   unchecked, say:

   ```yaml
   tune:
     ranges:
       - {start: 0s, duration: 4s}
       - {start: 30s, duration: 8s}
   ```

   The SDR renditions are tuned on the SDR sample, and the HDR ones on
   the HDR sample. An HDR-only video's SDR-only encoders are tuned on
   the HDR sample, tone-mapped as a render would.
2. For each encoder, it searches the anchor renditions for the quality
   setting that just reaches the target VMAF. The anchors are the
   shortest and tallest renditions each VMAF model scores (plus the
   middle with `anchors: 3`). With the built-in model, whose 4K variant
   takes over at 2160p, a 480p–2160p ladder has anchors at 480p, 1440p
   and 2160p.

   The searches are independent, and each runs one trial encode and
   scoring at a time, which leaves most of a big machine idle. So
   `tune.jobs` of them run at once: by default one per eight CPU
   threads, so 3 on a 28-thread Mac and 8 on a 64-thread
   Threadripper. Set it in your global config to suit each machine,
   or with `--jobs`. Encoders judged at the same size share one
   reference, which is made once.
3. It interpolates the renditions in between, linearly in log height.
   Models score on different scales, so it never interpolates across
   two of them: doing that put 1440p as much as 25 CRF too high.
4. It writes each rendition's `quality`, and `bitrate` for encoders
   that cap it, into the video's sidecar, under `hdr` for the HDR
   encodes, along with `tuned_for`, the codec. Each value gets a
   comment saying how it was found.

Review the sidecar, then render as usual.

```yaml
# written by videoencoder tune
renditions:
  av1-2160:
    tuned_for: libsvtav1
    quality: 31 # tuned 2026-10-31: VMAF 90.5 (target 90)
  av1-1440:
    tuned_for: libsvtav1
    quality: 29 # interpolated by tune 2026-10-31 for VMAF 90
    hdr:
      quality: 24 # interpolated by tune 2026-10-31 for VMAF 90
```

With a `vmaf_model`, the comments name it instead of "VMAF".

Each rendition is scored against the sample scaled to its own size, a
lossless reference, using VMAF's 4K model at 2160p. The score
therefore measures what the encoder lost, not detail the smaller size
couldn't hold anyway. HDR is tone-mapped to SDR for scoring, since
VMAF is an SDR metric.

`tune.vmaf_model` picks the VMAF model. The default, `v0`, is
libvmaf's built-in v0.6.1, with its 4K variant at 2160p. Anything else
is the path of a libvmaf JSON model, such as Netflix's v1 models.
`vmaf_model_2160` replaces it for 2160p and up. Each model scores on
its own scale, so pick `target_vmaf` for the model. Trials scored with
one model are never reused for another.

`tune.hdr` sets `target_vmaf`, `vmaf_model` and `vmaf_model_2160` for
the HDR renditions. Unset, they follow the SDR settings: the target
falls back to the rendition's `target_vmaf`, then `tune.target_vmaf`,
and both models follow the SDR ones unless `hdr.vmaf_model` is set. A
rendition's own `hdr.target_vmaf` beats them all.

```yaml
tune:
  target_vmaf: 95
  vmaf_model: /opt/vmaf/vmaf_v1.0.16_3d0h.json
  hdr:
    target_vmaf: 93
    vmaf_model: /opt/vmaf/hdr_vmaf_v1.1.8_3d0h.json
    vmaf_model_2160: /opt/vmaf/hdr_vmaf_v1.1.8_1d5h_2160.json
```

An HDR model, one whose JSON has a PQ `conversion_target`, judges HDR
as HDR. It converts both sides to the PQ ICtCp 4:2:0 16-bit pictures the model
expects instead of tone-mapping them. Both are also scaled to the
model's display height (its `resolution.display`, 1080 or 2160), so a
480p rendition is judged as it looks on a 1080p screen: bicubic to
enlarge, lanczos to shrink, as libvmaf does it. ffmpeg does all of
this, and libvmaf is given a copy of the model without its
`conversion_target`. libvmaf 3.2 ignores it, and newer versions act on
it only when built with zimg, which static ffmpeg builds often aren't;
this way scores are the same with any of them. An HDR model can't
judge SDR, so with one as `tune.vmaf_model` SDR renditions fall back
to `v0`, with a warning; put it under `tune.hdr` instead. These
models are clipped to 0–100, like the others.

Three kinds of rendition are left as configured. Ones marked
`tune: false` are useful for fixed rungs, such as a bitrate-capped one
for slow networks. Ones taller than 2160p are left alone because VMAF
has no model for 6K or 8K, so set those by hand, or with
`quality_from` relative to a tuned rendition. Ones with `quality_from`
follow their reference, which tune may change.

Every trial encode is logged to `tune-results.csv` in the video's
`outdir`. Each trial is keyed by everything that affects its score:
the source's content, the sample's position and length, the encoder's
arguments, the reference, and the ffmpeg version. A later run reuses
the trials that still apply. Asking for VMAF 93 after 95 starts from
what the earlier run found, and repeating a run encodes nothing.
Delete the file to start over.

VMAF 95 is a demanding target. Very noisy footage, such as falling
snow, can look fine at 90 for a fraction of the bits.

## Profiles and pipelines

A pipeline builds a video's stream in stages, fastest first: say a
quick stage of three heights with fast encoders that can be published
within minutes, then a full stage of every height with slow ones. Each
stage names a profile, an overlay on the video's config with the
encoders that stage uses:

```yaml
profiles:
  fast:
    encoders:
      h264: {preset: x264-faster}
      h265: {codec: hevc_qsv, quality: 25}
      av1:  {preset: svtav1-p5, args: [-preset, "7", -pix_fmt, yuv420p10le]}
  full:
    encoders:
      h264: {preset: x264-faster, args: [-preset, slow, -pix_fmt, yuv420p, -profile:v, high]}
      av1:  {preset: svtav1-p5, args: [-preset, "2", -pix_fmt, yuv420p10le]}
pipelines:
  default:
    stages:
      - {name: fast, profile: fast, renditions: ["*-480", "*-1080", "*-2160"], tune: true}
      - {name: full, profile: full, tune: true}
```

A profile's `renditions` and `tune` merge into the video's settings as
another layer would, so a profile can add, change or drop (with
`null`) renditions, or aim at another `target_vmaf`. Its `encoders` are
different: each replaces the video's encoder of that name entirely,
rather than merging with it, since a fast stage's `hevc_qsv` shares
none of the full stage's `libx265` options. The renditions of a
replaced encoder drop their own `quality` and `tuned_for`, because a
quality chosen for one encoder means nothing to another; they take the
profile encoder's quality until tuned.

A stage has:

- `name`, unique in its pipeline.
- `profile`, or none to encode with the video's own settings.
- `renditions`, globs over rendition names; unset means every one.
- `tune: true` to tune the stage's renditions under its profile, before
  it renders them.
- `publish`, true unless set to false: publish when the stage is done.
- `after`, an earlier stage this one waits for.
- `preference`, which stage's encode the stream keeps when two build
  the same rendition; by default its position, so later stages win.

A render runs the stages in order. Each encodes its renditions under
its profile, then the stream is packaged from every encode so far and,
unless the stage says `publish: false`, published. So the fast stage's
stream is up within minutes, and the full stage's replaces it later.
Audio, posters and seek thumbnails are shared, and built once.

Every rendition fills a slot: its source (and so its dynamic range),
its encoder and its height. When two stages build the same slot, the
stream keeps one encode, the one from the stage with the higher
preference, or the smaller file on a tie. A rendition marked
`keep: all` is kept beside the others instead, for experiments. Once
the new stream is packaged, the encodes that lost their slots are
deleted, and a later run doesn't build them again: a stage skips a
rendition whose slot already has a preferred encode. Preference only
compares current encodes, so rebuilding the fast stage never displaces
a finished full one, and a fast encode that's stale (say its quality
was retuned) is simply replaced. Two stages with the same settings for
a rendition share one file.

Slots in `plan`, `--rebuild` and `--only` start with the stage's name:
`fast:main/av1-1080`. A glob without a `:` matches every stage's, so
`--rebuild av1-*` rebuilds the AV1 renditions of all of them, and
`--rebuild 'full:*'` only the full stage's. `plan` lists each stage's
renditions and what it would do with each.

On a cluster the stages overlap rather than wait for one another: each
stage's tasks queue at a lower priority than the one before, so the
full stage uses workers the fast one leaves idle without holding it
up. `after: fast` on a stage makes it wait for the fast stage instead.
Packaging and publishing still happen one stage at a time.

`--pipeline` picks the pipeline for `render`, `plan`, `encode` on a
cluster, and `tune`; the default is the one named `default`. A config
without one has an implied single stage of every rendition with the
video's own settings, and its slots have no stage name, as before.

`videoencoder tune` tunes each stage that says `tune: true`, under its
profile, and writes a profile's qualities to the sidecar under
`profiles.<name>.renditions`, so each stage keeps its own:

```yaml
profiles:
  fast:
    renditions:
      h265-1080:
        tuned_for: hevc_qsv
        quality: 23 # tuned 2026-12-04: VMAF 95.1 (target 95)
```

A config without pipelines tunes as before.

A render tunes first, too: for each stage that says `tune: true`, the
renditions whose quality isn't tuned for their encoder, such as a new
rendition, or one whose profile now uses another encoder. It then
renders with what it found. `plan` lists what a render would tune. A
quality set by hand, which a render shouldn't retune, wants
`tune: false` on its rendition. A render doesn't yet notice a quality
tuned for another target or VMAF model; run `videoencoder tune` after
changing those. Every tuning stage tunes before any stage renders.

## Publishing

With `publish.to` set, each render ends by delivering the stream, or
a files output's files, to the named targets. A target is one of:

- `dir`: a local directory, which gets copies.
- `link`: a local directory, which gets hard links. It falls back to
  copies where it can't link, such as across filesystems.
- `s3`: an S3-compatible bucket (SeaweedFS, MinIO, AWS).
- `command`: one of the host's delivery commands, described below.

```yaml
publish:
  to: [seaweed]
  targets:
    www:     {dir: /srv/www/videos/{name}}
    plex:    {link: /space/plex/Backgrounds}
    seaweed: {s3: {bucket: video, prefix: "{name}/"}}
    deck1:   {command: {name: hyperdeck, once: true, params: {host: hyperdeck1, path: /sd1/}}}
```

- **What's uploaded.** Only new or changed files. Manifests go last,
  so a player never sees one that points at a missing file.
- **Caching.** Key-named files are marked immutable, and manifests are
  marked `no-cache`. Every file gets its proper `Content-Type`.
- **Deleting.** Nothing is deleted unless you pass `--prune`. Even
  then, a target can only be pruned if its `dir` or `prefix` contains
  `{name}`, so pruning one video can never touch another.
- **S3 settings.** An `s3` target also accepts `endpoint`, `region`
  and `profile`. With no `endpoint`, `$S3_ENDPOINT_URL` is used.
- **Credentials** never go in config files. They come from
  `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, or from
  `~/.aws/credentials`.

To serve a bucket straight to browsers, it needs public read access
and CORS headers that allow your site's origin and the `Range` header.

A delivery command is defined only in the host's own config, under
`commands:` in `~/.config/videoencoder/config.yaml`, the same as
`paths:`. On a cluster, that's the master's config, since publishing
runs on the master. A tree's `videoencoder.yaml` or a sidecar can name
a command and fill in its parameters, but can't define one. So
whoever can write a tree can choose ffmpeg arguments, but can never
choose a program for the master to run.

```yaml
commands:
  hyperdeck:
    argv: [lftp, -e, 'set net:max-retries 2;set net:timeout 10;mirror -c -e -I "*.HD.mov" -R {dir}/ {path};quit;', "{host}"]
```

(Without the `set` commands, lftp would keep trying a deck that's off
for hours.)

In `argv`:

- `{name}` is the video's name, and `{dir}` its `streamdir`.
- An argument that is exactly `{files}` becomes one argument per file
  in the stream.
- Any other `{param}` must be given by the target's `params`, and the
  target can give no others.

Parameter values may only contain letters, digits and `. _ / : @ + = ,
-`, and can't start with `-`. That way a value can't add a command to
an lftp script, a shell, or an option. The command runs in `streamdir`
with no shell. If it exits non-zero, its last lines of output go in the
error. A render checks that every command target names a command this
host has, with its parameters, before it encodes anything. `--prune`
doesn't apply to commands.

By default a command runs after each video. One that copies the whole
`streamdir`, like `hyperdeck` above, only needs to run once: with
`once: true` on the target, it waits for the last video of the run.
Videos with the same command, parameters and `streamdir` share one
run of it. It runs even if some videos failed, for the ones that
didn't, and if one target's command fails, the others still run. A
command that uses `{name}` or `{files}` can't be run once.

## Cluster (in progress)

videoencoder is growing a mode where one host, the master, hands encodes
to several workers sharing storage. So far there's enrollment, a master
that workers connect to, renders submitted as goals, and status.
Workers take what fits their budgets, and the master hands each task to
the worker that would finish it soonest; tuning still runs locally.

```
videoencoder cluster init --addr scottdesk.internal,10.0.0.72   # on the master, once
videoencoder cluster enroll render1                            # on the master, per host
videoencoder cluster enroll --role client studio               # a host that only runs the CLI
videoencoder cluster list
videoencoder cluster remove render2
```

`init` makes a private CA and the master's certificate in
`~/.config/videoencoder/cluster/`, and writes `master.yaml`. `enroll`
opens one ssh connection, using whatever `ssh` normally uses (or the
command given with `--ssh`), and runs `videoencoder cluster join` on the
host, which must already have `videoencoder` on its `PATH`. The host
makes its own key, which never leaves it, and saves the certificate the
master signs, the CA, and `worker.yaml` or `client.yaml` with the
master's address. After that, hosts talk to the master over mutual TLS;
ssh isn't used again. `remove` revokes a host's certificates, and the
master refuses them from its next handshake.

To update videoencoder, restart the master on the new version before any
worker. A master refuses reports with fields it doesn't know, so a newer
worker's encodes would be stopped after 10 minutes and run again.

```
videoencoder master                 # on the master; usually a service
videoencoder worker                 # on each worker; usually a service
videoencoder worker --check         # what this worker would report
videoencoder workers                # on a client: the master's view of its workers
```

On a host with `client.yaml` (including the master, which `init`
enrolls as a client), rendering goes to the cluster:

```
videoencoder encode 2026/20261101-foo    # or with no command, as before
videoencoder status                      # every goal, newest first
videoencoder status 20261203-175325-9af0 # one goal's videos and tasks
videoencoder watch                       # follow the newest live goal
videoencoder cancel 20261203-175325-9af0
videoencoder --local 2026/20261101-foo   # render here instead
```

`watch`, in the log at the bottom of its screen or with `--tui off` as
plain lines, says when each ffmpeg command starts on a worker, stalls,
goes back to the queue or ends, and when each video is done. Joining a
goal partway lists what has happened so far, with the times it happened:

```
time=07:05:12 msg="Encode started" video=20260607-longmire outputs=uhd/hdr worker=render2
time=08:41:55 msg="Encode done" video=20260607-longmire outputs=uhd/hdr worker=render2 elapsed=1h36m43s fps=29.8
time=08:41:58 msg="Video done" video=20260607-longmire finished=178 of=200
```

A goal's status lists running encodes first, the ones with the most
time left at the top, then those waiting for a worker or still to
come, then finished ones. The encodes one ffmpeg makes take two lines:
how it's doing and where, then the encodes. The fps is the average since
that ffmpeg started:

```
  running on scottdesk · 36% · 20:01 at 23 fps, about 35:35 left
    hdr/av1-4320
  running on render2 · 45% · 6:10 at 88 fps, about 7:32 left
    hdr/av1-480, hdr/av1-720, hdr/av1-2160, hdr/h265-480, hdr/h265-720
  waiting for a worker · settings changed
    sdr/av1-480, sdr/av1-720, sdr/h264-480
  package       queued
```

`videoencoder tune` on a client is a goal too, and so is the tuning a
render does first. The searches still run on the master, but each
lossless reference is a task, and each trial's encode and scoring run
together as one task, on a worker whose ffmpeg has libvmaf. The trial's
encode goes to a scratch directory on the worker's own disk, so only
the scoring's logs come back. Every search runs at once, so the queue
decides how many trials run. Trials are cached in
`tune-results.csv` as before, so a goal that's resumed after a master
restart replays its searches from the cache.

`encode` turns its paths into logical paths with this host's `paths:`,
so they must be under a mapped root, and submits them to the master as
a goal. The master checks that the targets exist and their configs load
before accepting it, then does exactly what a local render does, with
ffmpeg sent to workers, then packages and publishes on the master. The
client watches it in the terminal UI, or as log lines; Ctrl-C only
detaches, and the goal keeps running. `--rebuild`, `--only`, `--to`,
`--publish`, `--prune` and `--thumbnails` carry over; `--outdir` and
`--streamdir` don't yet.

Goals are files in the goal directory: `state:` in `master.yaml`, or
`goals/` under the `state` logical root if `paths:` maps one (on the
NAS, so another host can take over as master), or
`~/.local/state/videoencoder/goals`. A goal still running when the
master stops stays live and resumes when it starts again, rebuilding
only what isn't done. `master.lock` in that directory keeps two masters
off it: the running master rewrites it every 10 seconds, and another
refuses to start while it's under a minute old, unless given
`--take-over`. Finished goals are kept for a week. A resumed goal
doesn't rebuild again what `--rebuild` already rebuilt before the
restart.


Workers never listen. Each dials the master, says hello, and keeps a
request for work open, reconnecting with backoff if the master goes
away. Workers and clients renew their certificates over the same
connection when two thirds of their life has passed, and the master
renews its own. Every key and certificate is ML-DSA-65, and the API's
TLS 1.3 key exchange is pinned to the X25519MLKEM768 hybrid, so nothing
in the cluster depends on classical signatures or key exchange alone.

The master runs ffmpeg on workers through a runner that stands in for
the local one, so the rest of videoencoder doesn't change. Each command
becomes a task leased to one worker at a time. Paths in it are written
by logical root (`{{root:webvideo}}/2026/...`) and mapped through each
worker's own `paths:`, so a worker gets only tasks for trees it mounts.
A root counts as mounted only while its directory has something in it:
an empty directory is most likely the mount point of a share that
isn't mounted, and writing there would fill the host's own disk.
Workers check every minute and tell the master when a root comes or
goes, and `worker --check` marks the roots it can't reach.
Its inputs' sizes are checked first, so a wrong or stale mount fails
before ffmpeg starts. A task names its tool, not a binary: workers run
only `ffmpeg`, from `ffmpeg:` in `worker.yaml` or the `PATH`.

When a worker starts, it lists the encoders its ffmpeg has, and runs a
five-frame test encode of each hardware encoder (QSV, NVENC, VAAPI,
VideoToolbox, AMF), since ffmpeg lists those whether or not the host
has a device for them. The master sends a task only to a worker with
every encoder it uses. `worker --check` prints what a host would offer.
A worker runs several tasks at once, within a budget: by default its
CPU threads and 80% of its memory, and for each hardware device, a
number of sessions. The master estimates what each task needs from its
ffmpeg command: the threads and memory each output's encoder takes at
its height, threads for decoding, and a session per hardware-encoded
output. Decoding a big source for a fast encoder, such as 4K for x264
at 1080p, can take more threads than the encoding. A task bigger than a
worker's whole budget still runs on it when it's idle, so nothing waits
forever, but not one that needs more memory than the worker's budget
while another worker's budget would hold it: that one waits for the
bigger worker. Too many threads only slows a task; too little memory
gets it killed. So a busy worker may also go past its threads by half
the budget, counting a task as no more than the whole budget, while
memory and device sessions must fit. In `worker.yaml`:

```yaml
threads: 24          # leave some CPU for the host
memory_gb: 48
devices:             # only for more than one device of a kind, or to set sessions
  - {kind: qsv, path: /dev/dri/renderD128, model: A310, sessions: 3}
  - {kind: qsv, path: /dev/dri/renderD129, model: A310, sessions: 3}
```

Each task's hardware outputs share one device, the one with the most
sessions free. Encoder arguments that name a device can say
`{device}`, such as `args: [-qsv_device, "{device}", ...]`, and the
worker fills in the device's path.

A device's `model` names its class, `kind/model`, such as `qsv/A310`
(or just `qsv` without a model), and tuning pins hardware encoders to
a class, since another generation of the same kind may encode
differently at the same quality setting. A tune on the cluster runs a
hardware encoder's trials only on the class the connected workers have
the most sessions of, keeps those trials apart from other classes' in
`tune-results.csv`, and records the class in `tuned_for`:

```yaml
h265-1080:
  tuned_for: hevc_qsv qsv/A310
  quality: 23 # tuned 2026-12-04: VMAF 95.1 (target 95)
```

Renders using that quality run only on `qsv/A310` devices. When no
connected worker has the class any more, or a hardware quality was
tuned without one (by a local `videoencoder tune`), a render on the
cluster counts it as untuned, so a `tune: true` stage tunes it again.
Software encoders aren't pinned: the ffmpeg version in their trials'
key already covers what matters. A local render ignores pins.

The master learns how fast each worker is. Every task carries an
estimate of its work: decoding its input plus each output's encode,
from the input's size and length and rough speeds per encoder family
(x264, x265, SVT-AV1, each kind of hardware) on a typical 16-thread
host. When a task finishes, the master compares how long it took with
what it predicted for that worker and adjusts the worker's speed for
the families in it: fully the first time, halfway after that. Until
then a worker's speed is guessed from its thread budget. When a worker
asks for work, the master estimates for every worker that could run a
task when it would be free and how long the task would take it,
multiplied by its `cost:` from `worker.yaml` (1 normally; 3 means it's
used only when that clearly helps). The asking worker gets the task
only if its estimate is within 25% of the best; otherwise the task
waits for the better worker. Speeds are wall time, so a worker that
runs several tasks at once learns the speeds it has when busy.

Workers also report each task's CPU time and peak memory. When a task
uses more memory than estimated, the estimate for its encoders at
those heights is raised to cover what it used. What's learned is kept
in `learned.json` in the goal directory, and shown by
`videoencoder workers` and the status page.

A goal works on up to 24 videos at once, so with several workers a
folder of videos is spread across them. How many are really encoding
depends on what the workers have room for: the rest wait in the queue,
earlier videos first. Videos that are only waiting are listed as still
to come.

In a cluster, a video's work runs at once rather than in turn: each
source's encodes, the audio and the posters are separate tasks, and
take as many workers as are free. Packaging still waits for them all.
If one fails, the rest still finish, so the next run has less to do.

A local render encodes all of a source's stale renditions with one
ffmpeg, so the source is decoded once. In a cluster, a big ladder is
split into batches that run on different workers, when that pays for
decoding the source again. If the fastest worker able to run the whole
ladder would take under a minute, or only one worker can run it, it
stays whole. Otherwise it's split into as many batches as
there are workers that can run part of it, with at least 30 seconds of
work in each. Renditions for one kind of hardware device stay
together. The rest go largest first, each onto the batch with the
least work that some worker could still run, so an 8K AV1 ladder
becomes something like "8K and the small renditions" and "the 4K to 6K
ones". The batches are sized for the workers' memory, the largest
for the worker with the most, the next for the next, and so on, so
workers with less memory get a batch they can hold rather than every
batch fitting only the biggest. A batch too big for every worker's
memory is split again. The
split uses the workers connected when the render starts, so after a
restart the master waits out its 15 seconds of grace first, and a
resumed goal gets the same batches as before, letting its running
tasks be adopted.

Workers can be taken out of service and their work moved:

```
videoencoder workers drain render1        # finish its tasks, then take no more
videoencoder workers pause render1        # take no more until resumed
videoencoder workers resume render1
videoencoder workers cost scottdesk 3     # use it less eagerly, until it restarts
videoencoder workers cost scottdesk 3 --save
videoencoder workers bounce render1       # move everything it's running elsewhere
videoencoder tasks bounce 5476f66a09a1    # move one task (its lease, from status)
```

A drain is for a reboot or a driver update: `workers` shows the worker
`draining` while its tasks finish, then `drained`, and it's back in
service once its worker process restarts. A pause lasts until `resume`,
across restarts of the worker or the master. A cost change applies to
work not yet leased; it lasts until the worker restarts, or with
`--save` until changed again. Saved costs and pauses are kept on the
master, in `workers.json` in the goal directory, not in the worker's
`worker.yaml`. Bouncing stops a task's ffmpeg within 5 seconds (with
SIGTERM, then SIGKILL 10 seconds later if it's still going), removes
its partial, and runs it again elsewhere if another worker can,
without counting as a failure. Work done so far is lost.

A task that hasn't encoded anything more for 15 minutes is flagged as
stalled: the master logs a warning, and the status page and `watch` show
how long it has gone without progress. `workers` shows its worker as
`stalled`, and the worker gets no new tasks until the stalled one moves
or ends, since whatever stopped it (a hung NFS mount, say) would likely
stop the next one. Nothing is killed: ffmpeg also says nothing while it
finishes a big file, so a flagged task may yet complete. To give up on
it, `tasks bounce` runs it again elsewhere. If its ffmpeg is hung in the
kernel, it can't be stopped, and the worker needs a reboot.

When a hardware encoder fails to start or its device fails (ffmpeg's
QSV, NVENC, VAAPI, VideoToolbox or AMF device errors), the worker takes
that device out of use for 30 minutes, and the task tries again
elsewhere, on another device of the same worker if there's no other
worker, without counting as a failure for the first few times.
`workers` shows such a device as out of use. Every hour, while it's
idle, a worker checks its encoders and devices again, and tells the
master if they've changed, so a device that's added, removed or fixed
is noticed without a restart.

Each attempt writes its own partial files, named for the worker and
lease, so two attempts at one task never share a file. The worker
heartbeats every 5 seconds. A lease with no heartbeat for 60 seconds is
given to another worker. A worker that can't reach the master keeps
its task running for up to 10 minutes, so a restarting master doesn't
cost it any work: when the master is back, the worker says hello again,
listing what it's running or has finished, and the master adopts it
for the goal that asks for that task again (matched by what the task
does, not by lease). For its first 15 seconds a restarted master hands
out no new work, so a resumed goal doesn't start a second copy of a
task a worker is still reconnecting with. A running task no goal
claims within 5 minutes is stopped, and an unclaimed finished one's
output deleted. A worker that restarts says hello with nothing running,
and the master requeues its old tasks at once. Before running a
command, the master deletes partial files in its output directory that
haven't changed for a day, left by workers that died. When an attempt succeeds, the master renames
its partials into place; a late duplicate's output is deleted. A task
that fails moves to another worker if there is one, and after three
failures the error, with the end of ffmpeg's stderr, goes back to
whatever submitted it. Cancelling stops the running ffmpeg and removes
its partials.

The master also serves a read-only status page on port 8480 (in
`master.yaml`, `status: {listen: "127.0.0.1:8480"}` moves it, `""` turns
it off, and `tls: true` serves it over HTTPS). It needs no certificate,
since it can't change anything: it's a separate listener with none of
the API's handlers, answering only `GET /`, `/status.json` and
`/events`. It shows the goals, the workers, the roots each maps, the
tasks running and how far each has got, and how many are waiting. With `tls: true` it presents the master's ML-DSA
certificate from the cluster's private CA, which browsers won't trust,
and most can't verify at all yet; plain HTTP is the default for that
reason.

## encbench

encbench answers the question "which encoder settings give the
smallest file at a given quality, and at what cost in encoding time?"

You give it a directory of sample clips and a set of named flagsets.
For each sample and flagset, it searches for the quality setting
(CRF or the encoder's equivalent) that just reaches a target VMAF. It
then records the answer's size, bitrate, encode time and quality
scores.

It searches rather than sweeping the range, which typically takes
3–8 encodes per pair. Every encode is logged, so adding a sample or a
flagset only runs the new combinations.

The sample masters used in the "Video Encoding for the Web in 2026"
posts, about 98 GB in all, can be downloaded with
[`fetch-samples.sh`](fetch-samples.sh):

```sh
./fetch-samples.sh -n             # list what it would download
./fetch-samples.sh -d masters     # all of them, into masters/
./fetch-samples.sh heron3 cnc     # only these
```

It can be rerun at any time: complete files are skipped, interrupted
downloads resume, and masters that have changed on the server are
downloaded again.

### encbench configuration

```yaml
# bench.yaml
samples: samples        # directory of sample clips, about 30 s each
workdir: work
scales: [2160, 1080]    # test at these heights; taller samples are downscaled once
target_vmaf: 95
vmaf_model: v0          # built-in model below 2160p
vmaf_model_2160: vmaf_v0.6.1.json  # the 1080p model at 2160p too
hdr:                    # HDR samples
  target_vmaf: 92
  vmaf_model: hdr_vmaf_v1.1.8_3d0h.json
  vmaf_model_2160: hdr_vmaf_v1.1.8_1d5h_2160.json
vmaf_threads: 4         # libvmaf n_threads
vmaf_jobs: 3            # scorings run at once
references:             # score a sample against another file in samples/
  yuri-h265.mov: yuri.mov
seed_results: mac-results.csv  # another machine's log, to start searches at its answers
seed_vmaf_delta: 0.02   # and accept them if VMAF is this close (default 0: always search)
batch: 1                # quality settings each search tries per round (see Batches)
keep: answer            # or all: also keep every scored encode, in workdir/objects
flagsets:
  x265-medium:
    args: [-pix_fmt, yuv420p10le, -c:v, libx265, -preset, medium]
  svtav1-p5:
    args: [-c:v, libsvtav1, -preset, "5"]
  x264-faster:
    args: [-pix_fmt, yuv420p, -c:v, libx264, -preset, faster]
    sdr_only: true      # skip HDR samples
  nvenc-hevc:
    args: [-c:v, hevc_nvenc, -preset, p7]
    quality: {flag: -cq:v, min: 20, max: 45, step: 0.5}
  qsv-hevc-hwdecode:
    input_args: [-hwaccel, qsv, -hwaccel_output_format, qsv]  # before -i
    args: [-vf, "vpp_qsv=format=p010", -c:v, hevc_qsv, -preset, medium]
ladders:                # several flagsets in one ffmpeg (see Ladders)
  web-5:
    answers: render3-results.csv  # whose answers set each rung's setting
    rungs:
      - {flagset: x264-faster, height: 1080}
      - {flagset: x265-medium, height: 1080}
      - {flagset: svtav1-p5, height: 1080}
      - {flagset: x265-medium, height: 2160}
      - {flagset: svtav1-p5, height: 2160}
```

- **Quality ranges.** Each flagset's quality flag, range and step
  default from its encoder. x264 and x265 search CRF 10–40, SVT-AV1
  and libaom 10–63, NVENC `-cq:v` 15–51 in steps of 0.25 (it rounds
  finer values down to a quarter, so 33.0 through 33.2 are one encode),
  and VideoToolbox `-q:v`, where higher is better. Override them with
  `quality`. Changing a flagset's step searches its samples again:
  logged settings between the new steps are ignored, and those on
  them are reused.
- **Bitrate searches.** A flagset can search a bitrate instead of a
  quality setting, as with Quick Sync's VBR. Set `scale: log` and the
  settings step by a fraction of themselves rather than a fixed
  amount: `step` is in natural-log units, so 0.05 is about 5% per
  step (adjusted so that whole steps span the range), and settings
  are rounded to four significant figures. VMAF is close to linear
  in the log of the bitrate, which suits the search's interpolation,
  and a fixed step that is fine at 2 Mb/s is far too fine at
  300 Mb/s:

  ```yaml
  hevc-qsv-vbr:
    args: [-c:v, hevc_qsv, -preset, medium, -maxrate, 400M]
    quality: {flag: -b:v, min: 2000000, max: 300000000, step: 0.05, scale: log,
              seed: 60000000, higher_is_better: true}
  ```

  Ladder rungs can't take a `quality_offset` from a log-scale
  flagset.

  `linked` flags follow the setting: each gets the setting times its
  `factor`, rounded to a whole number, so a VBR search can cap the peak rate at a multiple of
  whatever bitrate it tries. Linked flags are part of the flagset's
  identity, and rows record them as `-maxrate x2`:

  ```yaml
  hevc-qsv-vbr-cap2:
    args: [-c:v, hevc_qsv, -preset, medium]
    quality: {flag: -b:v, min: 2000000, max: 300000000, step: 0.05, scale: log,
              seed: 60000000, higher_is_better: true,
              linked: [{flag: -maxrate, factor: 2}]}
  ```
- **Scales.** A sample taller than a scale is downscaled once with
  Lanczos, and the copy is cached in `workdir`. A sample no taller
  than a scale is used as it is. Encodes are scored at the sample's
  size, with the 4K model at 2160p unless `vmaf_model_2160` says
  otherwise.
- **VMAF models.** `vmaf_model` and `vmaf_model_2160` pick libvmaf JSON
  models, as for `tune`. `hdr` sets `target_vmaf`, `vmaf_model` and
  `vmaf_model_2160` for HDR samples, falling back to the SDR settings.
  An HDR model scores HDR samples as HDR; any other model scores them
  tone-mapped. Each row's `scorer` names the model, and only rows
  scored the way the config says count. Changing a model searches
  again, and changing it back reuses the earlier encodes.
- **Input arguments.** `input_args` go before `-i`, for decoder
  options: decoding on the GPU that encodes (`-hwaccel qsv` or
  `-hwaccel cuda`, with `-hwaccel_output_format` to keep the frames
  there) times the whole pipeline in hardware. They're part of the
  flagset's key, and logged in `input_args`. Samples are still scaled
  in software beforehand (see Scales), so hardware decoding only helps
  at a sample's native size.
- **References.** A sample is normally scored against itself. To
  measure what a lossy master costs, use `references` to score an
  export against the original it was made from.
- **Timing on another machine.** Encodes are keyed by what was
  encoded, not where, so copying a `results.csv` to a new machine
  makes its searches look done. Instead, give the new machine a
  `workdir` of its own and the old log as `seed_results`, which is
  read but never written. A search that the old log answers (same
  sample name, flagset args and scoring) starts at that answer and
  tries its neighbors first, so it usually takes two encodes, both
  timed. If the new machine's encodes differ slightly, as x264's do
  with a different thread count, the search widens from there. With
  `seed_vmaf_delta: 0.02` as well, an encode at the old log's answer
  that passes, with a VMAF within 0.02 of the old log's, is accepted as
  the answer without trying its neighbor, which the old log already
  found to fail. That's usually one encode per search. Accepted rows
  have the old log's VMAF in `seed_vmaf`. Anything else searches as
  above.
- **Batches.** With `batch: N`, each search tries up to N quality
  settings per round instead of one. They're encoded by a single
  ffmpeg, which decodes the sample once for all of them, and scored in
  parallel. Once the answer is bracketed, the settings spread across
  the bracket rather than crowding the best guess, so a guess that's
  off doesn't cost a round. A search then takes fewer rounds but more
  encodes: with seeds 3 to 60 steps from the answer, one setting at a
  time averages about 5.2 rounds and 5.2 encodes, 2 at a time 3.6
  rounds and 7.0 encodes, and 4 at a time 3.2 rounds and 11.5 encodes.
  It pays only where a second encode costs much less than the first,
  and that depends on what limits the encoder. On an RTX 4090, at
  1080p, a second `hevc_nvenc` encode added 7% at `-preset p4` (each
  of its two NVENC engines takes one), 33% at `h264_nvenc -preset p1`,
  and 74% at p7 with `-tune uhq`, which keeps both engines busy alone.
  Software encoders sharing the same cores gain little. So
  `batch_by_encoder` sets it per encoder (as `-c:v` names it) and a
  flagset's own `batch` overrides that, with `batch` the default for
  the rest. The batch's encodes share their time, so their rows are
  logged with `timed` false, and a search that ends on one encodes the
  answer again by itself and logs it again, timed. That later row is
  the one reports use. An interrupted run re-times the answer next
  time, without searching again.
- **Ladders.** A search times one encode at a time, which leaves most
  of a big machine idle. A ladder measures it fully loaded, the way
  videoencoder makes a video's renditions: one ffmpeg decodes the
  sample once, scales it once per height (with Lanczos, as the scaled
  copies are made), and encodes every rung from those frames. Each
  rung uses a fixed setting: the answer that `answers` (by default
  `seed_results`, else this log) has for its flagset on the sample's
  version at its height, so every machine encodes the same thing.
  Heights must be among `scales`, since a rung is scored against that
  version, and rungs taller than the sample are left out. A rung the
  answers lack fails the ladder on that sample. A rung with
  `quality_from` (another of `scales`) instead encodes at its flagset's
  answer at that height plus `quality_offset`, kept within the
  flagset's quality range, as videoencoder's `quality_from` renditions
  do for heights VMAF can't judge, such as
  `{flagset: svtav1-p6, height: 4320, quality_from: 2160, quality_offset: 4}`.
  Each rung is logged as
  a row of its own, with the ladder's name in `ladder` and an ID of
  its rungs and settings in `ladder_key`. The rows share the whole
  run's time, CPU and turbostat measurements, so they're logged with
  `timed` false and a shared `batch_id`, and their `flagset_key` is
  the rung's own, so searches, answers and reports ignore them. A
  ladder is done once the log has its `ladder_key`, and runs again if
  its answers change. `run` runs ladders after the searches, and a
  queue job lists a ladder by name among its flagsets.
- **Color limits.** `min_ciede2000`, `min_chroma_psnr`,
  `max_color_shift` and `max_color_flicker` can fail encodes for color
  errors, which VMAF ignores entirely. All of them are off by default.
  The color measures are always recorded either way, and reports flag
  outliers.
- **CPU measurements.** On Linux, if this user can run `turbostat`
  without sudo, it samples the machine every 2 seconds while each
  encode runs, and the encode's row records the samples' average busy
  clock, IPC, package and core power, last-level cache hit rate and
  package temperature at the end (`cpu_*` columns), where the CPU
  reports them; AMD chips, for one, don't report the temperature to
  turbostat. They're the whole machine's, which during an encode is
  mostly ffmpeg. Sampling, rather than one reading at each end, keeps
  package power right on AMD chips drawing over 200 W: Linux keeps
  their energy count from a 32-bit register and reads one more than
  half its range apart as a wrap, so a Threadripper's encodes longer
  than about two minutes had nonsense package power before
  (2026-11-24); their other `cpu_*` columns are fine. [`turbostat-setup.sh`](turbostat-setup.sh)
  sets up the permissions on Ubuntu; without them, or on macOS, the
  columns are empty.

### encbench commands

```
encbench [-config bench.yaml] run [-n] [-sample GLOB] [-flagset GLOB]
encbench [-config bench.yaml] report
encbench [-config bench.yaml] prune [-n]
encbench queue [-watch] [-report=false] [-poll 5s] [-tui auto] [-http ADDR] [-http-token-file F] DIR
```

- **`run`** searches every unfinished sample and flagset pair. `-n`
  shows what would be encoded, and `-sample` and `-flagset` limit the
  run.
- **`report`** prints the answers as Markdown tables, one per sample.
- **`prune`** deletes kept encodes of samples and flagsets no longer in
  the config.
- **`queue`** works through a directory of work files, one sample and
  flagset (a *unit*) at a time, in a terminal UI. See below.

Encodes run one at a time, so timings are comparable. Scoring runs in
parallel between encodes. While an encode runs, the queue shows how
much of the sample it has encoded and an estimate of the time left,
and both commands log that every minute. Don't run anything else CPU-heavy on the
machine while encbench is running, or the timings will be meaningless.

### encbench queue

`encbench queue DIR` is a long-running way to line up work. Each
`.yaml` or `.yml` file in `DIR` is either an ordinary bench config, which
runs all of its flagsets on all of its samples, or a job that names a
config and picks some of it:

```yaml
config: ../x264-tunes-1080p.yaml
flagsets: [x264-ultrafast-kf10-film, "x264-*-kf10-film"]
samples: [20180529-band.mp4, "2026*-sdr.mov"]   # optional; default all
report: ../report-x264-film.md                  # optional
```

A config's ladders count as flagsets here, after its flagsets, so a job
can list one: `flagsets: [web-5]` runs that ladder on each sample.

Files run in name order, so names like `00-h264.yaml`, `10-h265.yaml`
and `50-av1-8k.yaml` set their priority. Within a file, flagsets run in
the order the file lists them (or the config does). Each flagset runs
on every sample, in the order listed or else by name, before the next
flagset starts. Entries can be globs, and an entry that matches nothing
is an error.

Only one unit runs at a time. Before starting each one, the queue
rescans `DIR`:

- A new file with a lower name runs next.
- A deleted file's remaining units are dropped.
- An edited file is parsed again. Units that `results.csv` already
  answers are skipped, as `run` skips them.
- A file that doesn't parse, or names a flagset or sample that doesn't
  exist, is shown with its error and skipped until it changes.
- A unit that fails is retried once, after everything else has run,
  and after that only when its file changes.

Edits never affect the unit that is already running.

Before each unit, the queue waits while DaVinci Resolve has a `.mov`
open for writing, or while a `videoencoder` or another `encbench` is
running, so that timings stay clean.

When a file's last unit finishes, the queue writes its report to
`report-<name>.md` in `DIR`, or to the path the job's `report:` gives.
`-report=false` turns this off.

Without `-watch`, the queue exits when nothing is left to run. With it,
the queue keeps polling for new work.

In the terminal UI:

- **`p`** pauses after the current unit, or resumes.
- **`q`** quits after the current unit finishes.
- **Ctrl-C** abandons the current unit and quits. Encodes that were
  already scored are kept in `results.csv`, so a later run picks up
  where this one stopped.

Without a terminal (`-tui off`), the queue logs to stderr, and an
interrupt abandons the current unit.

With `-http ADDR`, such as `-http :8090`, the queue also serves a web
view, alongside the terminal UI or without it. The page shows what the
terminal UI does and updates as the queue changes. Its **Pause** button
works like `p`. The same is available as JSON:

- `GET /api/state` is the queue's state.
- `GET /api/events` streams it as server-sent events, on every change.
- `GET /api/results` is every row of the results logs the queue's work
  files write to (usually one, `workdir/results.csv`), so another
  machine can collect them without ssh. Fields have the CSV's column
  names, metrics a row lacks are `null`, and a row still being appended
  is left out. `format` changes only if a field is renamed, removed or
  changes meaning; new fields may appear without a change. Each row's
  `log` indexes `logs`, the logs' paths.
- `POST /api/pause` and `POST /api/resume` pause after the current unit,
  and resume.

It also serves files, for scoring encodes on another machine (with
cvvdp, say) without ssh. A request names a file by ID, never by path,
and only files the queue's configs name are served, through an
`os.Root` of the config's workdir or samples directory, so neither
`..` nor a symlink reaches anything else. Range requests work.

- `GET /api/files/encode/{out_sha256}` is a kept encode: one in the
  object store (`keep: all`), or a pair's best encode in `keep/` whose
  size matches its row. Its `ETag` is the SHA-256.
- `GET /api/files/sample/{sample_id}` is the file a row's encodes were
  made from (the sample, or its scaled copy), and
  `GET /api/files/reference/{sample_id}` the file they were scored
  against, where that's another (see `references`).
- `GET /api/files/source/{source_id}` is the unscaled file in `samples`.
- `GET /api/files/index` lists what the routes above can serve, with
  sizes.

The web view has no login. Anyone who can reach the address can watch
the queue, read its results and pause it, so `-http localhost:8090` keeps it to this
machine. `-http-token-file F` makes the file routes, but not the
rest, require the token in `F` as `Authorization: Bearer TOKEN`.

### encbench output

These are all in `workdir`:

- **`results.csv`.** One row per encode, appended as it finishes:
  - the sample, flagset, arguments and quality setting
  - size and bitrate
  - wall, user and system time, and peak memory
  - VMAF: mean, harmonic mean, 1st percentile and NEG
  - PSNR for each plane
  - CIEDE2000 and the color shift and flicker measures
  - the ffmpeg version and host
  - the CPU model and thread count, and the encoder library's version
    and the SIMD it chose where it reports them (for example
    `x265 4.3+1-e9b8812 (NEON Neon_DotProd Neon_I8MM)`, or
    `macOS 26.5.1` for VideoToolbox, or the GPU and driver for NVENC,
    Quick Sync and VA-API, such as
    `NVIDIA GeForce RTX 4090, driver 615.71.09`), so timings from
    different machines and builds can be told apart
  - `timed`: whether the times are the encode's own. They aren't for
    an encode made in a batch, whose times are the whole batch's;
    its answer is logged again, timed, after a re-run by itself.
  - `batch_size` and `batch_id`: how many encodes shared the ffmpeg
    run, and an ID shared by the rows of a batch of more than one
  - the sample as encoded: `width`, `height`, `fps`, `duration_s`,
    `color_transfer` and `color_primaries`; `source`, the file it came
    from, at `source_width` by `source_height`, and `source_id`, that
    file's content identity; and `sample_id`, the sample's, derived
    from it
  - the encode as ffprobe sees it: `out_codec`, `out_profile`,
    `out_level` (as ffprobe reports it: H.264's level times 10, HEVC's
    times 30, AV1's level index), `out_pix_fmt`, `keyframes`, and
    `peak_kbps_1s`, the most bits in any one second; and `out_sha256`,
    the file's SHA-256, which shows whether two encodes really are the
    same
  - `vmaf_model`, `target_vmaf`, `pass` (whether it met every
    threshold) and `score_s`, how long scoring took
  - `scored_from`: for an encode whose file is byte-identical to one
    already scored (same `out_sha256`, sample, reference and scorer),
    the key of that encode, whose scores the row copies instead of
    scoring again; its `score_s` is 0. Rate-controlled encoders do
    this: Quick Sync VBR, for one, gives the same file for every
    `-b:v` within a few percent.
  - `row_id`, unique to the row; `encbench_version`, the build; and
    `config` and `job`, the config file and the queue's work file

  Rows logged before a column was added leave it empty. Interrupting a
  run loses only the scorings in progress.
- **`failures.csv`.** Encodes, scorings and runs that failed, with the
  error, sample, flagset, setting, job and versions. Failures have no
  row in `results.csv`.
- **`best.csv`.** The answer for each pair, regenerated on every run.
  Changing `target_vmaf` re-ranks the results without re-encoding
  anything already measured.
- **`keep/`.** The best encode of each pair, kept for comparing by eye.
  Other encodes are deleted once they've been scored, unless `keep` is
  `all`.
- **`objects/`.** With `keep: all`, every scored encode, as
  `objects/<first two>/<out_sha256>.mp4`, so byte-identical encodes
  share a file. Each pair's best encode in `keep/` is a hard link to
  its object. Ladder rungs and timing re-runs aren't kept.
- **`sample-files.json`.** Where the files behind each `sample_id` and
  `source_id` are, for serving them by ID.

### How encbench measures quality

- **Frame pairing.** Frames are paired by position, not timestamp.
  Timestamps round differently between containers, and pairing by
  timestamp can compare frames that don't match.
- **Upscaling.** Encodes smaller than their reference are scaled back
  up (bicubic) before scoring.
- **HDR.** HDR samples are encoded as HDR. Both sides are tone-mapped
  to SDR for VMAF unless `hdr.vmaf_model` is an HDR model. The color
  shift measures are computed in HDR itself.
- **Recorded scores.** Each row records the mean VMAF, its harmonic
  mean and 1st-percentile frame score, and VMAF NEG. The 1st percentile
  catches a bad second that the mean hides. NEG discounts the score
  boost that sharpening earns.
- **Color.** Each row also records chroma PSNR, CIEDE2000, and
  ΔE_ITP block measures of local and flickering color casts. VMAF is
  blind to chroma: a 20° hue rotation still scores 99.9.

Bitrate at a fixed VMAF varies by more than a factor of 100 across
footage:
- **Nearly static clips** reach VMAF 95 at 4K in a few Mb/s.
- **Handheld and action footage** needs tens of Mb/s.
- **Dense noise** like falling snow needs 100 Mb/s or more.

AV1 usually needs the fewest bits and H.264 the most.

[`DESIGN.md`](DESIGN.md) has the details and the reasoning behind
them.

## encscore

`encscore` scores encodes that `encbench queue -http` serves with
metrics encbench doesn't run inline, for now ColorVideoVDP (cvvdp),
on a machine of its own. The queues keep encoding while it works. It
fetches files over HTTP (see the file routes under encbench queue),
never ssh.

```
encscore [-dir encscore] [-cache-gb 200] [-watch] [-poll 1m] [-batch 8] [-http ADDR] JOB.yaml|JOBDIR...
```

A job names queues, which of their encodes to score, and how:

```yaml
hosts: [http://render3:8090, http://render2:8090]
token_file: token       # if the queues use -http-token-file
select:                 # every field set must match; lists may be empty
  samples: ["*@1080p.mov"]
  encoders: [libx265]
  flagsets: ["x265-*"]
  heights: [1080]
  sha256s: []           # particular encodes, by out_sha256
  ladders: false        # ladder rungs are left out unless true
scorers:
  - metric: cvvdp
    display: standard_fhd
    heights: [1080]     # only samples of these heights
    transfer: sdr       # or hdr (PQ and HLG), or empty for both
    device: cuda:0      # cvvdp --device; empty lets it choose
    gpu_mem: 8          # cvvdp --gpu-mem, in GB
  - metric: cvvdp
    display: user55_8k
    display_models: display_models.json
    heights: [4320]
```

- **What gets scored.** Every row a job selects whose encode and
  sample the queue can serve (`/api/files/index`) is scored by every
  scorer that applies to it, against the file encbench scored it
  against: the sample, or its `references` file.
- **Each output once.** A score is keyed by the scorer, the row's
  `sample_id` and its `out_sha256`. A byte-identical encode of the same
  sample is scored once, whichever queue, flagset or setting produced
  it, and a key already in `scores.csv` is never scored again.
- **Scorer identity.** A scorer is named by cvvdp's version (read from
  its Python package, or `-cvvdp-version`), the display model, and a
  hash of `display_models`. Upgrading cvvdp or editing a display model
  starts new scores instead of mixing them with old ones.
- **Batches.** The encodes of one sample are scored in batches
  (`-batch`), one cvvdp run each, so the model loads once per batch. A
  batch's time is split evenly among its encodes. A scoring that fails
  three times is skipped until encscore restarts.
- **Caching.** Fetched files are cached in `DIR/cache` by content:
  encodes by SHA-256 (checked as they arrive), samples and references
  by sample ID (checked by size). The least recently used files past
  `-cache-gb` are removed.
- **Running continuously.** With `-watch`, encscore keeps going,
  looking for new rows every `-poll`. A directory argument stands for
  every `.yaml` file in it, read again on every pass, so jobs can be
  added as it runs.
- **Output.** Scores go to `DIR/scores.csv`, one line per encode and
  scorer:
  - `key`, `scorer`, `metric` (`jod`) and `value`
  - `sample_id`, `source_id` and `out_sha256`, to join to encbench's
    rows
  - `score_s`, and where it was scored: `host`, `device` and `time`
  - `from`, `sample`, `flagset` and `quality`: the queue and row it was
    found by, for reading by eye
- **Web view.** `-http ADDR` serves `GET /api/state` and
  `GET /api/scores` (the log as JSON) without a login.
