---
name: バージョン境界の後方互換チェック
description: 独立したバージョンを持つコンポーネント同士が出会う設計・レビューで使用します。境界ごとに厳格か寛容かを決め、接続のたびのバージョン申告と確認、探しに行く側による古い相手の吸収、再発見と再接続の扱いを定めています。quagent では run とイメージの間は厳格、hub と run の間は寛容です。
---

# Backward compatibility check

Use when designing or reviewing how two components with independent versions meet: a coordinator and its agents, a launcher and the image it boots, a hub and the sessions it collects. Decide deliberately where a version mismatch is detected and who absorbs it, instead of letting it happen by accident.

## Decide each boundary: strict or lenient

- Strict boundary (fail fast): the side that cannot work correctly with a mismatched peer refuses to start and prompts an update. Use it where the pair is deployed together and a mismatch means broken behavior, such as a launcher and the image it boots.
- Lenient boundary (absorb): the side that goes out, discovers peers, and connects to them absorbs older peers. Use it where peers are long-lived and started independently, and the connecting side is the one able to carry the compatibility burden.
- Write the choice down per boundary. Do not let one boundary's policy leak into the other: a pair can be strict at one seam and lenient at the next.

## Version declaration and verification

- Each side states its version when connecting, including on reconnect, and the other side checks it.
- Artifacts that get booted or loaded, such as disk images and cloud-init images, carry a version identifier the launcher can read before starting.
- A mismatch is handled where it is detected, and the handling is visible: a refused start with an update prompt at a strict boundary, or absorption noted in state or logs at a lenient one. Silent misbehavior is the failure mode this check exists to prevent.

## Discovery and reconnection

- The discovering side does not hold the only copy of the connection state. Each peer persists its own endpoint (for example its socket) in its own state, so a coordinator restart does not orphan peers that are still running.
- After a restart, the coordinator rediscovers peers from their state and reconnects to them itself. It does not wait for peers to come back, and it does not refuse them for being old at a lenient boundary.
- Version verification runs on every connect and reconnect, not only on the first connect.

## Worked example: quagent hub, run, and image (decided 2026-12-22)

- run vs cloud-init image is strict: at startup the run checks the image version, refuses to start on a mismatch, and prompts to update the image.
- hub vs run is lenient: the hub actively searches the runs' state, connects to the runs, and absorbs runs whose image or version is old. Being old is never a reason for the hub to refuse a run.
- Runs hold their socket in their own state. When the hub restarts, it rediscovers the sockets, reconnects, and verifies versions during that handshake, absorbing differences on the hub side.
