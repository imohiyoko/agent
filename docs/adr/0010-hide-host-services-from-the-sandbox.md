# ADR 0010: サンドボックスから、外で動く常駐のサービスに頼めないようにする

- 状態: Accepted
- 日付: 2026-12-29
- 決めた人: agent(imohiyoko の委任、2026-11-23)
- きっかけ: 定期診断で、サンドボックスの外のプロセスに仕事を頼める経路が見つかった(Linux と macOS に 1 つずつ、どちらも high)。imohiyoko の依頼(2026-12-29)で直す。
- 補足するもの: [ADR 0002](0002-lightweight-native-sandbox-and-egress-proxy.md) の 1 と 3
- 番号: 0009 は、開いている PR が使っているので空けてある。

## 要旨

- **困りごと**: ファイルの書き込みと通信を止めても、同じ機械で動く常駐のサービス(Docker、systemd、ssh-agent、launchd、Keychain など)に頼めれば、サンドボックスの外でコマンドを動かしたり、秘密を読んだりできる。
- **決定**: 外のサービスへの口は、既定で閉じる。
  - Linux: ホストの unix socket を隠す。
  - macOS: Seatbelt の規則を `(deny default)` から始め、使ってよいサービスを名前で並べる。

## 決定

### Linux

パスのある unix socket はファイルとして繋がるので、`--unshare-net` でも読み取り専用の bind でも止まらない。

1. `/run`(と `/var/run`)を空の tmpfs に置き換える。常駐のサービスの socket はほとんどここにある。NixOS の `/run/current-system` だけは見せる(`PATH` の先で、socket は無い)。
2. 起動のたびに `/proc/net/unix` を読み、ほかの場所(`~/.docker`、`~/.ssh/agent` など)にある socket を 1 つずつ `/dev/null` で覆う。
3. 一覧が読めないときは起動しない。
4. 宣言の `filesystem.writable` の中の socket は隠さない。そこは namespace に渡した場所で、同じ namespace のほかの実行が作った socket もあるため。
5. 一覧を作ってから覆うまでの間に socket が消えると、bwrap は起動をやめる。そのときは一覧から作り直して、5 回まで起動し直す(2026-12-29 追記)。覆わずに起動することはない。初めに隠した `deny_read` の対象が、やり直すときに無くなっていたら、隠せないので失敗にする。やり直すのは、中のコマンドがまだ動いていないと分かるときだけ(中で最初に動く `nsctl sandbox-init` が、準備の終わりをパイプで知らせる)。

名前空間が別なので、抽象 socket(パスの無いもの)には元から届かない。

### macOS

`(allow default)` をやめて `(deny default)` にする。許すのは次のものだけ。

| 種類 | 許すもの |
|---|---|
| プロセス | 起動と fork。signal と情報の取得は、同じサンドボックスの中だけ |
| ファイル | 読み取り(`deny_read` と状態の置き場所を除く)、宣言した場所への書き込み。前と同じ |
| 通信 | 自分の namespace の proxy と gateway の port。前と同じ |
| サービス(`mach-lookup`) | 利用者とグループの名前、一時ディレクトリ、ログ、通知(`notify(3)`)、ネットワークの設定、ファイルの監視(FSEvents) |

一覧は `internal/sandbox/sandbox.go` の `darwinServices`。足すときは、そのサービスが「ほかのプログラムを起動しない・秘密を渡さない・代わりに通信しない」ことを確かめる。

わざと外したもの:

| サービス | 外した理由 | 使えなくなること |
|---|---|---|
| launchd、LaunchServices、Apple Events | 外でプログラムを動かせる | `launchctl`、`open`(ブラウザを開くことも)、`osascript` でのほかのアプリの操作 |
| SecurityServer、securityd | Keychain を読める | `security`、Keychain を使う認証情報の補助(`git-credential-osxkeychain` など) |
| trustd、ocspd | 証明書に書かれた URL を、proxy を通さずに取りに行く | OS に証明書の検証を任せるプログラムの HTTPS(Go で書かれた `gh` など) |
| pasteboard | 人のクリップボードを読める | `pbcopy`、`pbpaste`、画像の貼り付け |

Claude Code の API の通信は、平文の `http://` で認証情報の経路に送るので影響しない。
OS に検証を任せるプログラムで外と話したいときは、`network.allow` の代わりに認証情報の経路(平文で受けて proxy が TLS を付ける)を使う。

## 限界

- Linux: 起動した**後**に、`/run` と `/tmp` の外で作り直された socket は隠せない。長く動く対話の実行では、`~/.docker`、`~/.ssh`、`~/.gnupg` などを `filesystem.deny_read` に書いておく(ディレクトリごと隠れる)。
- Linux: 相対パスで bind された socket は、`/proc/net/unix` から場所が分からないので隠せない。
- macOS: 許したサービス自身に不具合があれば、そこから外に出られる。
- どちらも、読み取りはホスト全体が既定のまま(隠すのは `deny_read` と nsctl の状態)。

## 確認の状態(2026-12-29)

どれも `internal/sandbox/` のテストで、サンドボックスの外では同じ操作ができることも一緒に確かめた。

- **確認済み**(Linux、bwrap 0.9.0、実行した結果): HOME と `/run` に置いたホストの unix socket に、中から繋がらない。
- **確認済み**(macOS 15、CI の実機、実行した結果):
  - 中から `launchctl submit` で外のプログラムを動かせない。
  - Keychain の項目と、クリップボードを読めない。
  - shell、`git`、`python3`、`node`(ファイルの監視を含む)、loopback での待ち受け、子プロセスへの signal は動く。
- **未確認**: macOS で、Claude Code・Codex CLI・Gemini CLI を実際に動かすこと。動かないときは、`log stream --predicate 'eventMessage CONTAINS "deny"'` で拒否されたサービスの名前を見て、`darwinServices` に足してよいかを判断する。
- **未確認**: trustd を外したときの、Go で書かれたプログラムの HTTPS の失敗(上の表に書いた影響は、仕組みからの推測)。

## 検討した代替案

| 案 | 利点 | 欠点 |
|---|---|---|
| Linux: seccomp で `socket(AF_UNIX)` を止める | 後からできた socket にも効く | 中で unix socket を使う道具(tsx、Python の multiprocessing、git の fsmonitor など)が動かなくなる |
| Linux: `/` を見せず、要る場所だけ bind する | 読み取りも狭くなる | 道具の置き場所が機械ごとに違い、宣言が重くなる。別の ADR で考える |
| macOS: `(allow default)` のまま、危ないサービスだけ拒否する | 動かなくなるものが少ない | 知らないサービス、macOS の更新で増えたサービスが開いたままになる |
