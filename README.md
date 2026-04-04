# PiHub

PiHubは、PCとRaspberry PiをLANケーブルで直結するだけで、PC画面をPiのHDMIへ表示し、同時にWebページでも視聴できる構成を目標にしたプロジェクトです。

## 構成

- PC側アプリ `cmd/pihub-pc`
  - X11/Wayland(Hyprland)画面を低遅延でキャプチャ
  - ffmpeg tee出力でPiへ2系統送信
    - HDMI表示用UDP: `5000`
    - Web視聴用UDP: `5001`
- Pi側アプリ `cmd/pihub-pi`
  - HDMI表示: `mpv` 優先、`ffplay` フォールバックでPiのHDMIへ直接全画面再生
  - Web視聴: `Go` のHTTPサーバが `8090` でMJPEG配信
  - 設定UI: `8080`
  - Wi-Fiスキャン/接続API
  - Miracast起動/停止API
- 自動起動
  - Pi: `pihub-pi.service`
  - PC: `pihub-pc.service` (user service)

## 要件との対応

- 仮想モニター追加と画面キャプチャ
  - `scripts/pc/add_virtual_monitor.sh`
  - `pihub-pc --ensure-virtual-screen`
- Pi HDMI出力
  - `mpv` / `ffplay` で受信映像をPiのHDMIへ直接全画面表示
  - `pihub-pi.service` はCLI環境のままDRM/KMS前提で動作します
- Web視聴
  - `http://<pi-ip>:8090/stream.mjpg` を直接配信
  - 単発確認用: `http://<pi-ip>:8090/snapshot.jpg`
- Webページ視聴
  - Piの `http://<pi-ip>:8080/viewer`
- 初回LAN接続で設定UI
  - `setup_pi.sh` が `nmcli` の shared mode で `eth0=192.168.50.1/24`
  - PCをLAN直結するとDHCP取得で `http://192.168.50.1:8080` へアクセス可能
- Wi-Fi自動接続
  - UIから `nmcli` で保存接続を作成し、以後自動再接続
- VPNプラグアンドプレイ
  - WireGuardセットアップスクリプト同梱

## インストール

### 1) Raspberry Pi側

```bash
cd PiHub
sudo bash scripts/pi/setup_pi.sh
```

実行後:

- 設定UI: `http://192.168.50.1:8080/`
- ビューア: `http://192.168.50.1:8080/viewer`

### 2) PC側

```bash
cd PiHub
# sudo を付けずに実行
bash scripts/pc/setup_pc.sh
```

`setup_pc.sh` は自動判定します。

- 既定: `--capture-backend auto` (X11grabを優先し、失敗時にWaylandキャプチャへフォールバック)
- WaylandでもXwaylandが利用可能ならX11経路で配信を継続します

Hyprlandで手動起動する場合の例:

```bash
~/.local/bin/pihub-pc --capture-backend wayland --wayland-display wayland-0 --width 1920 --height 1080 --fps 30 --target-host 192.168.50.1
```

必要に応じて仮想モニター:

```bash
bash scripts/pc/add_virtual_monitor.sh PIHUB-VIRTUAL 1920 1080 60
```

注: 物理出力名 (例: HDMI-1) を指定しないでください。レイアウトを壊さない仮想モニター名 (例: PIHUB-VIRTUAL) を使います。

注: 通常運用では headless 仮想出力を強制せず、実モニターをそのままWaylandキャプチャするのが安定です。headless出力は検証用途でのみ有効化してください。

注: GNOME/Waylandで直接キャプチャできない環境では、PiHubがデスクトップ通知で案内を出し、GNOME Network DisplaysやDiscord型の画面共有利用を促します。

注: `capture-backend auto` は display manager 非依存で動作し、X11grabとWaylandキャプチャを順に試行します。両方失敗時は GNOME Network Displays / Discord を起動案内します。

## Miracast

`miraclecast` がインストールされている場合、設定UIから以下を実行可能です。

- Miracast開始
- Miracast停止

注: チップセットやドライバ依存が強いため、環境によっては追加調整が必要です。

## VPN (WireGuard)

Pi側:

```bash
sudo bash scripts/pi/setup_vpn.sh
journalctl --user -u pihub-pc -e
```

PC側:

```bash
sudo bash scripts/pc/setup_vpn_client.sh <PI_PUBLIC_KEY> 192.168.50.1 10.44.0.2/24 wg0
```

## 動作確認

Pi:

```bash
systemctl status pihub-pi.service
curl http://192.168.50.1:8090/stream.mjpg
```

PC:

```bash
systemctl --user status pihub-pc.service
```

API疎通:

```bash
curl http://192.168.50.1:8080/api/status
curl http://192.168.50.1:8080/api/wifi/scan
curl -o /tmp/pihub-snapshot.jpg http://192.168.50.1:8090/snapshot.jpg
```

`stream.mjpg` は永続的なMJPEG接続なので、`curl` では止まりません。単発確認には `snapshot.jpg` を使ってください。

### 確実な切り分け手順 (推奨)

1) まずキャプチャを使わず、PCからテスト映像を送ります。

```bash
bash scripts/pc/send_test_pattern.sh 192.168.50.1 30 1280 720
```

2) Pi側で以下を確認します。

```bash
curl http://192.168.50.1:8080/api/status
curl -o /tmp/pihub-snapshot.jpg http://192.168.50.1:8090/snapshot.jpg
```

3) `api/status` の `real_frames` が増えるなら、Pi受信系は正常でPCキャプチャ側の問題です。

### 受信確認の基準

`/api/status` の次の項目を確認します。

- `has_live_frame`: `true` ならPCから実フレーム受信済み
- `real_frames`: 0より大きければ受信中
- `hdmi_running`: `true` ならPi側プレイヤー起動中
- `web_relay_running`: `true` ならWeb中継起動中

### トラブル時ログ

Pi側:

```bash
journalctl -u pihub-pi -e
```

PC側:

```bash
systemctl --user status pihub-pc.service
journalctl --user -u pihub-pc -e
```

## チューニング

- 低遅延化: `pihub-pc` の `--fps` を下げる、`--preset` を `ultrafast` 維持
- 帯域削減: `--width` と `--height` を下げる
- 画質改善: `--preset` を `veryfast` に変更 (CPU使用率増)
