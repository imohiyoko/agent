# ADR 0012: macOS では、繋いできた利用者を確かめ、口を実行ごとに分ける

- 状態: Accepted
- 日付: 2026-12-29
- 決めた人: agent(imohiyoko の委任、2026-11-23)
- きっかけ: 定期診断の指摘 2 件。proxy と MCP gateway に認証が無い(medium)。止めた後も残るプロセスがある(low)。
- 補足するもの: [ADR 0002](0002-lightweight-native-sandbox-and-egress-proxy.md) の 1、[ADR 0004](0004-per-namespace-mcp-gateway.md) の 2

## 要旨

- **困りごと**: Linux では、proxy の口は隠した unix socket で、プロセスも専用の名前空間に入る。macOS にはどちらも無い。
  - proxy と gateway は `127.0.0.1` の port なので、同じ機械のほかの利用者も繋げて、認証情報の経路と MCP の tool を使えた。
  - agent が別のセッションで起動したプロセスは、停止や時間切れの後も残り、proxy を使い続けられた。
- **決定**:
  1. 繋いできたプロセスの利用者を OS に聞き、`nsctl` と同じ利用者だけに答える。
  2. 実行ごとに port を分け、終わったら閉じる。

## 決定

### 1. 利用者の確認

- 接続ごとに、macOS の接続の一覧(`net.inet.tcp.pcblist_n`、`netstat` が読むもの)から、相手側の socket の持ち主を調べる。
- `nsctl` と違う利用者、または調べられない相手には答えず切る。監査ログに `connect` として残す。
- agent の設定は変わらない。

同じ利用者の、サンドボックスの外のプロセスは止めない。秘密のファイルを直接読める立場なので、ここで止めても守れるものが無い。
サンドボックスの中のプロセスは、Seatbelt の規則で自分の port にしか繋げない。

### 2. 実行ごとの port

- agent を起動するたびに、proxy と gateway の port を新しく開く。サンドボックスが許すのはその port だけ。
- 実行が終わったら、port と、中継中の接続(`CONNECT` を含む)を閉じる。残ったプロセスは、通信も認証情報も失う。
- 閉じた port は、`nsctl` が動いている間は使い回さない(最後の 4096 個)。残ったプロセスが、後の実行の口に繋げないようにするため。
- MCP の stdio の server は、これまでどおり namespace の port を使う。

### 3. 残ったプロセス

- 停止と時間切れのときは、親子の関係をたどって見つけたプロセスを、別のセッションにいても止める。
- agent が自分で終わったときは、同じプロセスグループの残りを止める。
- MCP の stdio の server は、プロセスグループごと止める(`npx` のように、別のプロセスを起動するものがあるため)。
- 実行の終わりは、agent の終わりで決める。残ったプロセスが出力を開いたままでも、5 秒で打ち切る(Linux も同じ)。

## 限界

- 親が先に終わって親子の関係が切れたプロセスは、見つけられないので残る。通信はできないが、書き込み先のファイルは変えられる。
- 接続の一覧の形は、公開された仕様ではない。macOS の更新で変わると、proxy が全部の接続を断る(開く方には倒れない)。そのときは監査ログに `caller unknown` と出る。
- `nsctl` を起動し直すと、閉じた port の記憶は消える。

## 確認の状態(2026-12-29)

- **確認済み**(出典: [XNU のソース](https://github.com/apple-oss-distributions/xnu)の `bsd/netinet/in_pcb.h`、`bsd/netinet/in_pcblist.c`、`bsd/sys/socketvar.h`、main ブランチ、2026-12-29 に確認): 接続の一覧の形と、持ち主の利用者が入ること。
- **確認済み**(GitHub Actions の macOS、[PR 18](https://github.com/imohiyoko/agent/pull/18) の CI、`TestDarwinRun`): 同じ利用者の agent が proxy と gateway を使えること。止めた実行の、別のセッションの子プロセスが止まること。自分で終わった実行の残りが、proxy を使えないこと。
- **未確認**: 別の利用者からの接続を断ること(`TestDarwinOtherUser`)。`sudo` で別の利用者になれないと飛ばすテストで、CI のログからは動いたかどうかが分からない。

## 検討した代替案

| 案 | 利点 | 欠点 |
|---|---|---|
| 実行ごとの合言葉を URL かヘッダーに入れる | OS の内部に頼らない | `{creds_url}` は agent の引数に入ることがあり、`ps` でほかの利用者に見える。`HTTP_PROXY` の認証に対応しない道具もある |
| サンドボックスの中で unix socket に中継する(Linux と同じ形) | 口がファイルの権限で守られる | macOS では中の中継も同じ loopback の port になり、ほかの利用者から繋げる |
