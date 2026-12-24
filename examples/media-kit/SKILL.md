---
name: media-kit
description: Use when inspecting local video metadata or converting video clips into GIFs without installing FFmpeg locally.
---

# Media Kit Workflow

## Execution
- Via CLI: `skrun exec media-kit -- <ffprobe|ffmpeg> [args...]`
- Via MCP Gateway: call `media-kit__exec` with `{"entrypoint": "ffprobe" | "ffmpeg", "args": [...]}`

## Operating Procedure
1. Before converting or processing any video, **always** inspect it first with `ffprobe`:
   ```sh
   skrun exec media-kit -- ffprobe -v quiet -print_format json -show_format -show_streams demo.mp4
   ```
2. If the video duration exceeds 30 seconds and the user did not specify a clip length, default to converting the first 10 seconds (`-t 10`) and inform the user to avoid generating oversized GIFs:
   ```sh
   skrun exec media-kit -- ffmpeg -y -t 10 -i demo.mp4 -vf "fps=12,scale=800:-1:flags=lanczos" out/demo.gif
   ```
3. Pass **relative file paths** inside the workspace (the container working directory is `/workspace`); never base64-encode media files or pass host paths outside the workspace.
