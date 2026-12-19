---
name: media-kit
description: Use when inspecting local video metadata or converting video clips into GIFs without installing FFmpeg locally.
---

# Media Kit Workflow

## Operating Procedure
1. Before converting or processing any video, **always** call `media-kit__probe_video` first to verify resolution, codec, and total duration.
2. If the video duration exceeds 30 seconds and the user did not specify a clip length, default to converting the first 10 seconds (`duration: 10`) and inform the user to avoid generating oversized GIFs.
3. Pass **relative file paths** inside the workspace only (never base64-encode video files).
