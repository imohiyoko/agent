# ADR 0013: HOME を既定で隠し、見せる場所を宣言する

- 状態: Accepted
- 日付: 2026-12-29
- 決めた人: imohiyoko(2026-12-29、選択肢を示して確認)
- きっかけ: 定期診断の指摘(medium)。サンドボックスの中から、ホストのファイルがほぼ全部読める。
- 置き換えるもの: [ADR 0002](0002-lightweight-native-sandbox-and-egress-proxy.md) の 3 の「読めないもの」

## 要旨

- **困りごと**: 読み取りは「`deny_read` に書いた場所だけ隠す」だった。書き忘れた鍵(`~/.ssh`、`~/.aws`、`~/.config/gh` など)や、ほかの namespace の作業場所を agent が読める。許した宛先があれば外に送れる。
- **決定**: `nsctl` を動かす利用者の HOME を隠す。見せるのは、宣言の `filesystem.readable` と `filesystem.writable` だけにする。

## 決定

```yaml
filesystem:
  writable:
    - ~/work/research
    - ~/agents/research
  readable:                  # HOME の中で、読み取りだけ見せる場所
    - ~/.local/bin           # claude などのコマンド(リンク)
    - ~/.local/share/claude  # その本体
```

| 場所 | 中からの見え方 |
|---|---|
| HOME の `writable` | 読み書きできる |
| HOME の `readable` | 読める |
| HOME のほか | 見えない |
| ほかの namespace の `writable`(HOME の外も) | 見えない。自分の `writable` と重なるときは見える |
| HOME の外(`/usr`、`/etc` など) | これまでどおり読める(`deny_read` を除く) |

- `deny_read` は、`readable` と `writable` より強い。
- agent や MCP server のコマンドが HOME の中にあって見えないときは、起動を断り、足す場所を言う。`nsctl doctor` も同じことを知らせる。
- `readable: ["~"]` と書けば、前と同じく HOME 全体が見える。`nsctl doctor` が警告する。
- HOME が `/` の利用者では動かさない(隠せないため)。

## 移り方

1. `nsctl doctor` を流す。
2. 「is in the home directory」と出たコマンドについて、表示された場所を `readable` に足す。リンクのときは、リンクの場所と本体の場所の両方が要る。
3. npm や nvm で入れた道具は、入れた場所ごと足す(例: `~/.nvm`)。

## 限界

- HOME の外に置いた秘密(`/etc` や `/srv` の、利用者が読めるもの)は見える。`deny_read` に書く。
- ほかの利用者の HOME は、OS の権限で読めるなら見える。
- `readable` に無い設定ファイル(`~/.gitconfig` など)は読まれない。要るなら足すか、agent の `home` に置く。

## 確認の状態(2026-12-29)

- **確認済み**(Linux、bwrap 0.9.0、テストを実行した結果): 鍵、HOME の直下、ほかの作業場所が読めないこと。`readable` の中のコマンドがリンク経由で動くこと。`deny_read` が勝つこと。
- **確認済み**(GitHub Actions の macOS、[PR 19](https://github.com/imohiyoko/agent/pull/19) の CI、`TestHomeIsHidden`): 上と同じこと。
- **未確認**: 本物の Claude Code・Codex CLI などを HOME に入れた形での動作。

## 検討した代替案

| 案 | 利点 | 欠点 |
|---|---|---|
| 有名な鍵の場所だけをいつも隠す | 今の宣言がほぼそのまま動く | 一覧に無い秘密は読める。「既定は拒否」にならない |
| `/` 全体を隠し、要る場所だけ見せる | 一番狭い | OS や道具ごとに要る場所が違い、宣言が重い |
