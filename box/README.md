# box

What runs inside a box, and the box's image.

| Path | What it is |
|---|---|
| `.` (package `box`) | boxd: the box's daemon. It reports to the server, is claimed with the work's settings, and serves the box's API on `:9095` (exec, files, wiring, screenshots, recording, takeover) and the scene on `:80`. |
| `cmd/boxd` | The boxd binary. |
| `cmd/boxctl` | A command-line client of boxd, plus fake control, upload and IMDS servers for tests. |
| `controlhttp` | The HTTP client boxd and hosts use to call the server (fresh connections when one goes bad). |
| `replayrender` | Plays an rrweb replay on the virtual display and renders it to mp4. |
| `image/` | The box image: `Dockerfile`, `entrypoint.sh` and the files a box carries (`files/`). |
| `boxd-api.md` | boxd's API, as the server calls it. |

## Build and test

```sh
docker build -f box/image/Dockerfile -t parallelpreview/box:latest .   # from the repository root
go test ./box/...
bash smoke/run.sh                                                      # the whole product on Docker, box included
```

boxd reads who it is from EC2's instance metadata, or from `SBX_IDENTITY_FILE` on machines without it:
the image's entrypoint writes that file from the user-data the host passes in `PP_USER_DATA`.

---

# box（繁體中文）

箱子裡跑的程式與箱子的映像：boxd（箱子的常駐程式）、boxctl、映像（`image/`）。
建映像、測試的指令同上。boxd 從 EC2 的 metadata 讀身分；沒有的機器從 `SBX_IDENTITY_FILE` 讀，映像的 entrypoint 用主機掛進來的 user-data 寫這個檔。
