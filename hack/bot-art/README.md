# Comment images

`build.sh` rebuilds the badge, button and status-panel SVGs in `website/static/bot/v1/`, which repository monitor comments link to. The documentation site publishes them at `https://orka-agents.github.io/orka/bot/v1/`.

```bash
bash hack/bot-art/build.sh website/static/bot/v1
```

It needs `ffmpeg` built with libwebp and `python3` (standard library only). It is not run in CI. With ffmpeg 6.1.1 the output matches the committed files byte for byte; other ffmpeg or libwebp versions can encode the masks slightly differently.

## How the panels are made

`calm-sea.png` is the 1024×1024 source drawing. It was generated with Azure OpenAI image generation and keeps its embedded C2PA content credentials.

Each panel is 864×230, a window of the drawing with its top-left corner at (80, 420). `build.sh` cuts three greyscale masks from it with ffmpeg and encodes each as WebP at quality 82:

| Mask | Used by | Contents |
| --- | --- | --- |
| `m-sea` | live, waiting, paused, needs-you | The sea, with the drawing's own fin erased from the box x 345–525, y 32–106 of the window, feathered 14 px at the sides and 10 px at the bottom |
| `m-empty` | queued, failed | The same sea, with the erased box filled by the water 200 px to its right |
| `m-fin` | live, waiting, paused, needs-you | The 180×74 fin at (425, 452) in the drawing, feathered the same way |

`botart.py` embeds the masks as `data:` URIs and writes a light and a dark panel for each of the six states. Each panel paints its ink colour through its sea mask; the panels with fins then paint it through the fin mask three times: full size at (345, 32), scaled 0.68 at (568, 49) and scaled 0.5 at (233, 57). Only the live panel animates, and its animation stops under `prefers-reduced-motion`. The badges are plain vector shapes and text. The buttons are plain vector shapes and text too, with a light and a dark version of each.

The files may contain only shapes, text and `data:` images: no script and no external references.

## Changing the images

- `v1` is append-only. Keep its assets for comments that already link to them. To change or remove an existing image, publish the new set in a new version directory. Update the default base URL in `internal/controller/repositorymonitor_comment_style.go` and `cmd/build/helmify/static/values.yaml`, update the Helm rendering test in `cmd/build/helmify/main_test.go`, and run `make manifests` to regenerate the staging chart.
- To add a badge or a button, add it to `BADGES` or `BUTTONS` in `botart.py` and rebuild. `TestRepositoryMonitorCommentImagesExistInTheSite` fails when the renderer can emit an image that the directory does not hold.
- For sharper panels, put a larger drawing in place of `calm-sea.png` and scale every pixel value in `build.sh` by the same factor: the crops, the erased box, the feather widths and the 200 px fill offset. The panels keep their 864×230 `viewBox`, so a larger mask is drawn more sharply.
