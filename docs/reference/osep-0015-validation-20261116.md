---
title: OSEP-0015 修复与验收记录（2026-11-16）
description: 本地控制面修复、219/221 现场证据、未完成项和后续修复顺序
---


# OSEP-0015 淇涓庨獙鏀惰褰?
## 鏈€鏂版敹灏剧粨鏋滐紙2026-11-16锛屾仮澶?2 Pod 鍚庯級

鐢ㄦ埛宸茬‘璁ゆ仮澶嶇幇鏈?OpenSandbox Server 涓?2 Pod锛屽苟缁х画鍏变韩鍏冩暟鎹柟妗堛€傚綋鍓嶅伐浣滄爲瀹屾垚浜?OpenSandbox 鍐呯殑鍏变韩鍏冩暟鎹帶鍒堕潰瀹炵幇涓庨獙璇侊細SQLite 淇濇寔榛樿锛涘彲閫?`store.type = "kubernetes"` 浣跨敤 namespaced `SnapshotRecord` CRD锛屽叿澶?UID/resourceVersion CAS銆丄BA 闃叉姢銆佸垎椤垫壂鎻忋€佺粨鏋勫寲 schema 闄愬埗銆佸惎鍔?discovery/OpenAPI 鏍￠獙浠ュ強 `get/list/create/update/delete` 浜旈」 SSAR fail-closed 棰勬銆侶elm/RBAC 涓烘樉寮忓彲閫夐」锛屼笉鏀瑰彉榛樿閮ㄧ讲銆?
鏈湴楠岃瘉缁撴灉锛歋erver 鍏ㄥ **1572 passed, 1 skipped, 28 warnings**锛涘叡浜厓鏁版嵁 focused **85 passed**锛汬elm **7 passed**锛汻uff clean锛涚敓浜т唬鐮?Pyright **0 errors**锛沗go test ./apis/sandbox/v1alpha1 -count=1` 閫氳繃銆傜嫭绔?API server 楠屾敹纭 stale update銆乻tale delete 鍜?ABA 鍧囪鎷掔粷锛寀nknown/type/enum/required/timestamp schema 閿欒鍒嗗埆杩斿洖 400/422锛屾祴璇曡褰曞凡娓呯悊銆?
杈圭晫淇濇寔涓嶅彉锛?19 鐜版湁涓氬姟閮ㄧ讲灏氭湭鍒囨崲鍒?Kubernetes metadata backend锛屾湭鍋氬巻鍙?SQLite 杩佺Щ锛沄M create/restore gates 浠嶅叧闂紝鐪熷疄 checkpoint銆乤rchive-only restore銆佹爣鍑?Pod restore銆乺estore-delete 鍘熷瓙鍗忚鍜?WarmMapping/lease 灏氭湭瀹屾垚銆傛鍓?221 鐨?containerd protobuf handler panic 浠嶆槸 P0 闃诲椤癸紱娌℃湁鍐嶆鍚戝叡浜?221 鍙戦€?checkpoint锛屼篃娌℃湁淇敼 containerd銆並ata銆丗irecracker 鎴?GPU webhook/controller銆?
璇佹嵁鐩綍锛歚.tmp-osep0015/verification-20261116/`锛涚嫭绔?API server 杩滅涓存椂璇佹嵁锛歚/tmp/osep0015-metadata-independent-20261116/`銆?
鏈疆瀹屾垚 OpenSandbox 鎺у埗闈紭鍏堜慨澶嶅拰鍥炲綊锛?*涓嶄唬琛?OSEP-0015 鍏ㄩ噺瀹炵幇瀹屾垚**銆?鏀瑰姩浣嶄簬鏃㈡湁 `feat/vm-snapshot` 宸ヤ綔鏍戯紱鏈疆鏂板淇灏氭湭閮ㄧ讲鍒?219銆?
## 21:30 鏇存柊锛氭仮澶嶅弻 Pod锛屾壒鍑嗙户缁叡浜厓鏁版嵁

鐢ㄦ埛鏈€鏂版槑纭€夋嫨鈥滄仮澶?2 Pod锛岀户缁鍓嶅叡浜厓鏁版嵁鏂规鈥濓紝鍙栦唬姝ゅ墠鍗?Pod 鍜屾殏缂撳喅瀹氥€?宸叉墽琛岀幇鏈?Deployment 鐨?1鈫?锛屽苟鏍稿疄 Server **2/2 Ready**銆佷袱涓?Service endpoints锛?controller 1/1锛?19/221 Ready銆?21 containerd PID 925179銆丯Restarts 2銆佸惎鍔ㄦ椂闂?18:33:52 鏈彉鍖栥€傜幇鏈?Server 浠嶄娇鐢ㄥ悇鑷?SQLite锛屽叡浜悗绔皻鏈疄鐜版垨閮ㄧ讲锛?鎭㈠鍙屽壇鏈湰韬笉瑙ｅ喅蹇収涓€鑷存€с€俈M create/restore gates 浠嶄繚鎸佸叧闂€?
鍗?Pod 鎸佷箙鍖栨帰閽堟病鏈夐€氳繃锛氱嫭绔嬪懡鍚嶇┖闂寸殑 carina-hostpath PVC 涓€鐩?Pending锛?鏃?volumeName锛汮ob 鍦?90 绉掓埅姝㈡椂澶辫触锛屽啓鍏ュ鍣ㄦ湭杩愯锛屽悗缁鍙?Job 鏈垱寤恒€?宸叉竻鐞嗘湰娆″懡鍚嶇┖闂达紝鏌ヨ纭涓嶅瓨鍦紝涔熸湭鐣欎笅瀵瑰簲 PV锛涙湭鏀瑰姩瀛樺偍缁勪欢銆?璇佹嵁锛歮etadata-pvc-baseline.json銆乵etadata-pvc-canary.json銆?metadata-restore-two-pods.json锛堝伐浣滄爲 verification-20261116 鐩綍锛夈€?
鏈湴鏂板鍙€?Helm server.strategy 鍜屽崟鍐欒€呯ず渚嬶紝榛樿鍙屽壇鏈拰婊氬姩绛栫暐涓嶅彉銆?鐪熷疄 Helm 娓叉煋娴嬭瘯 3/3銆侀粯璁や笌绀轰緥 lint銆丏ocs 鏋勫缓閫氳繃锛涜绀轰緥涓嶇敤浜庢娆″弻 Pod 閮ㄧ讲銆?涓嬩竴姝ユ寜宸叉壒鍑嗗叡浜璁″厛瀹炵幇璋冪敤鏂?UID/revision 鏉′欢鍐欙紝鍐嶅疄鐜?SnapshotRecord
浠撳簱銆佹寔涔呮彁浜ら樁娈点€丆RD/RBAC 鍜岀嫭绔嬪弻瀹炰緥 canary銆傚皻鏈繘琛屽巻鍙茶縼绉绘垨涓氬姟鍚庣鍒囨崲銆?
## 21:10鈥?1:14 鏇存柊锛歅ython SDK 鐜版湁蹇収鍚堝悓鍏煎

鏈樁娈佃ˉ榻愯鍒掍换鍔?9 涓?Python SDK 瀵?*宸叉湁**蹇収 API 鐨勬秷璐硅兘鍔涖€?鍚屾/寮傛 Sandbox 鍜?Manager 鏂板鍙€夊叧閿瓧 `snapshot_type`锛屼繚鐣欐棫鐨?name 浣嶇疆鍙傛暟鍙婄渷鐣ュ瓧娈佃涓猴紱鏀寔 Rootfs 201 鍜?VM 202 Creating銆?domain model 鍜岀敓鎴愭ā鍨嬩繚鐣?VM 绫诲瀷銆乤rtifact锛堝惈澶т簬 32 浣嶇殑 sizeBytes锛夈€?runtimeFingerprint銆乺untimeClassName 鍜屾湭鐭?`status.errorCode` 瀛楃涓层€?
鐙珛瀹℃煡鍙戠幇閲嶆柊鐢熸垚浼氳鐩栧巻鍙?DELETE 瀹夊叏瑙ｇ爜锛欻TML 500 琚鎶ヤ负杈撳叆
閿欒锛屾湭鍒楁槑 HTTP 429 鐨勪笟鍔￠敊璇爜涓㈠け銆傚厛澧炲姞 4 椤圭湡瀹?adapter + HTTP
MockTransport 鍥炲綊骞剁‘璁ゅけ璐ワ紝鍐嶅姞鍏ュ熀浜庨攣瀹氱敓鎴愬櫒 0.28.0 鐨勭獎鑼冨洿妯℃澘锛?鎭㈠ DELETE 鐨勫畨鍏ㄩ敊璇В鐮侊紱鏈洿鎺ユ墜鏀圭敓鎴愮墿浣滀负鍞竴淇銆?
| 妫€鏌?| 缁撴灉 |
| --- | --- |
| VM 鍚堝悓鏂板娴嬭瘯 | 18 椤癸紝鍏?RED 鍚?GREEN锛涘洓 facade 璇锋眰銆?01/202銆佽疆璇€佸垪琛ㄣ€佸埗鍝佸拰鏈煡閿欒鐮?|
| DELETE 閿欒鍥炲綊 | 鏂板 4 椤癸紝鍏?4 failed 鍚?4 passed锛涘悓姝?寮傛鐘舵€佺爜銆乺equest ID銆佷笟鍔￠敊璇爜淇濈暀 |
| Python SDK 鍏ㄥ | **247 passed锛? failed锛? skipped** |
| 鐢熸垚鍙噸澶嶆€?| 鐢变粨搴撶敓鎴愬叆鍙ｉ噸鐢熸垚锛?2 涓?lifecycle Python 鏂囦欢锛?*CHANGED_FILES=0** |
| SDK 鍏ㄨ寖鍥?Ruff / diff | 閫氳繃 |
| SDK 鍏ㄨ寖鍥?Pyright | 83 鏂囦欢锛?*8 errors銆? warnings**锛涜瘖鏂潎涓烘棦鏈?metrics/egress 鐨?optional access锛屼笌 HEAD 瀵瑰簲鏂囦欢鍩虹嚎鐨?8 椤规秷鎭竴鑷达紝鏈绉扮被鍨嬫鏌ラ€氳繃 |
| Python 鍖呮瀯寤?| `uv build` exit 0锛宻dist 鍜?wheel 鍧囩敓鎴愶紝鏈彂甯?|
| Docs 鏋勫缓 | exit 0锛?7.96s锛屾棦鏈?chunk-size 鎻愮ず |
| 鐙珛澶嶅 | 鍘?Important/P2 宸蹭慨澶嶏紱70 绉嶉敊璇搷搴旂粍鍚堜笌 HEAD 涓€鑷达紱鍚堝悓 22 椤广€佺浉鍏?lifecycle/manager 19 椤圭嫭绔嬮€氳繃 |

璇佹嵁浣嶄簬宸ヤ綔鏍?`.tmp-osep0015/verification-20261116/`锛?`sdk-vm-contract-red.log`銆乣sdk-delete-error-red.log`銆?`sdk-delete-error-green.log`銆乣sdk-python-full.log`銆?`sdk-python-full.xml`銆乣sdk-python-regeneration.log`銆?`sdk-vm-ruff.log`銆乣sdk-vm-types.json`銆乣sdk-vm-types-baseline.json`銆?`sdk-python-ruff-full.log`銆乣sdk-python-types-full.json`銆?`sdk-python-build.log`銆乣sdk-phase-docs-build.log`銆乣sdk-phase-remote.json`銆?
浠诲姟 8 鐨?active restore/delete 鍘熷瓙鍗忚浠嶆湭瀹炵幇锛氬綋鍓嶆病鏈夋寔涔呮仮澶嶅紩鐢ㄥ噯鍏ワ紝
鍗?Pod 鎴栬繘绋嬮攣涓嶈兘瑙ｅ喅 controller 涓庢寔涔呰祫婧愮殑鐢熷懡鍛ㄦ湡绔炰簤銆傚叡浜?metadata
瀹炵幇鎸夌敤鎴烽€夋嫨缁х画鏆傜紦锛屾湰闃舵涓嶅紩鍏ユ浛浠ｅ悗绔€?
**浠诲姟 9 浠呭畬鎴?Python 鐜版湁 API 鐨勬湰鍦板吋瀹归儴鍒?*锛屼粛缂?WarmMapping銆?鍏朵粬璇█/CLI 瀹屾暣娑堣垂鑰呭拰鐜板満楠屾敹銆?1:13:31 浠呬綔杩滅鍙鏀跺熬锛歋erver 鍜?controller 鍧?1/1锛屽墿浣?Server Pod Running銆丷eady銆乺estartCount 0锛屼袱鑺傜偣
Ready锛?21 containerd 浠嶄负 PID 925179銆丯Restarts 2銆佸惎鍔ㄦ椂闂?18:33:52銆?鏈儴缃叉垨鍙樻洿 VM gate锛屾病鏈夊啀娆″悜鍏变韩 221 鍙戦€?checkpoint锛屼篃鏈慨鏀逛笂娓?缁勪欢鎴?commit/push/鍙戝竷銆?
## 20:27鈥?0:38 鏇存柊锛氭帶鍒跺櫒鐘舵€佺珵浜変慨澶?
鏈浠呬慨鏀?OpenSandbox 鎺у埗鍣ㄣ€備簲澶勭姸鎬佸啓鍏ュ湪姣忔鍐茬獊閲嶈瘯鏃堕噸鏂版牎楠?鍘熻姹傜殑 CR UID銆乬eneration 鍜屽垹闄ょ姸鎬侊紝鏃?reconcile 涓嶅啀鎺ュ彈鍚屽悕閲嶅缓瀵硅薄銆?鏂?generation 鎴栧垹闄や腑鐨勫璞°€傛嫆缁濇椂杩斿洖閿欒锛屽仠姝㈣皟鐢ㄦ柟鍚庣画娴佺▼銆?
VM committing timeout 鏀逛负涓€娆＄姸鎬佹洿鏂帮紝鍚屾椂鍐欏叆 Failed銆乧ondition 鍜?`CHECKPOINT_TIMEOUT`銆傚啓鍓嶅鏍稿綋鍓?phase 鍜屾湡闄愶紱宸茬粡瀹屾垚鐨?Succeed 鎴?宸叉湁 runtime failure 淇濈暀銆傛椤规槸浠诲姟 3 鐨勫墠缃苟鍙戜慨澶嶏紝**涓嶄唬琛?agent銆?鎸佷箙 claim銆乤rchive 鎴栫湡瀹炴仮澶嶅凡缁忓疄鐜?*銆?
| 楠岃瘉 | 缁撴灉 |
| --- | --- |
| 鍘熷疄鐜板洖褰?| 韬唤鎷掑啓銆乬eneration 鍐茬獊閲嶆牎楠屽拰瓒呮椂鍘熷瓙鍐欏叆鍧囧鐜板け璐ワ紱淇濈暀 RED 鏃ュ織 |
| Windows 鎺у埗鍣ㄥ崟鍏冩祴璇?| **195 passed锛? failed**锛涙樉寮忔帓闄ら渶瑕?envtest 鐨?`TestControllers` |
| Linux/WSL 鎺у埗鍣ㄥ崟鍏冩祴璇?| 閫氳繃锛涘悓鏍锋帓闄?`TestControllers` |
| 瀹屾暣 `make test` | manifests銆乬enerate銆乫mt銆乿et 宸叉墽琛岋紱setup-envtest 涓嬭浇绱㈠紩鏃?TLS handshake timeout锛屽畬鏁村浠舵湭杩愯 |
| 鐙珛鍙瀹℃煡 | 鏈彂鐜扮‘瀹氱殑 Critical / Important / Minor锛涘鏌ヨ€呯嫭绔嬪璺戞柊澧?5 涓祴璇曞嚱鏁伴€氳繃 |
| Docs / diff | 鏋勫缓 exit 0锛?6.05s锛屾棦鏈?chunk-size 璀﹀憡锛沝iff 妫€鏌ラ€氳繃 |
| 闆嗙兢鍙澶嶆煡锛?0:38:29锛?| Server / controller 鍧?1/1锛宧ealth 200锛孲erver restartCount 0锛?19/221 Ready |
| 221 containerd | PID 925179銆丯Restarts 2銆佸惎鍔?18:33:52 鏈彉鍖?|

`make test` 鐨勭敓鎴愪笌鏍煎紡鍖栨楠や骇鐢熶簡宸ュ叿鐗堟湰/鏍煎紡宸紓锛涙湰娆℃湭鏀?CRD
婧愬畾涔夛紝宸叉仮澶嶈鍛戒护甯︽潵鐨勬棤鍏崇敓鎴愮墿鍜屾牸寮忔敼鍔紝淇濈暀鍘熸湁宸ヤ綔涓庢湰娆′慨澶嶃€?鏂板娴嬭瘯锛歚kubernetes/internal/controller/sandboxsnapshot_identity_test.go`銆?璇佹嵁浣嶄簬 `.tmp-osep0015/verification-20261116/`锛?`controller-identity-red.log`銆乣controller-identity-atomic-red.log`銆?`controller-snapshot-green.log`銆乣controller-unit-current.jsonl`銆?`controller-wsl-unit.log`銆乣controller-make-test.log`銆乣controller-phase-remote.json`銆?
鏈疆鏈儴缃插閲忋€佹湭鍙戦€?checkpoint銆佹湭閲嶅惎杩愯鏃讹紝VM gates 缁х画鍏抽棴銆?鍏变韩 metadata 鏂规缁х画鏆傜紦锛涘綋鍓嶅崟 Pod 鏃犳暟鎹簱鎸佷箙鍗风殑闄愬埗浠嶇劧瀛樺湪銆?

## 20:06鈥?0:16 鏇存柊锛氱敤鎴锋巿鏉冨崟 Pod 涓?Postman 楠岃瘉

鐢ㄦ埛鏄庣‘閫夋嫨鈥滃皢鐜版湁 OpenSandbox Server 缂╁埌 1 Pod锛屾槑纭厑璁告娆＄缉瀹光€濄€?鏈浠呭 `opensandbox-system/opensandbox-server` 鎵ц
`scale --current-replicas=2 --replicas=1`銆?0:07 宸叉敹鏁涗负 1/1 Ready锛?0:13
鍓╀綑 `opensandbox-server-8546f494ff-d8ppp` Running銆侀噸鍚鏁?0锛孲ervice 浠呮湁
`10.250.0.40` 涓€涓?Ready銆侀潪 terminating endpoint锛宧ealth 涓?200銆?Controller 淇濇寔 1/1锛涗袱鑺傜偣 Ready銆傛病鏈?HPA/PDB锛涙湭淇敼涓氬姟鏈嶅姟鐨勫叾浠栧壇鏈暟銆?姝ゆ巿鏉冩槸姝ゅ墠绂佹娴嬭瘯缂╁鐨勭壒瀹氫緥澶栵紝涓嶆墿灞曡嚦鍏朵粬鏈嶅姟鎴栬繍琛屾椂鎿嶄綔銆?
鍗?Pod 鏆傛椂閬垮紑绉佹湁 SQLite 璺ㄥ壇鏈笉鍙鐨勯棶棰樸€傚叡浜?`SnapshotRecord` CRD
鏂规宸茶ˉ鍏ョ増鏈潯浠躲€佽法鍓湰鎻愪氦闃舵鍜?fresh 鍒嗛〉瀹℃煡鎰忚锛屼絾鐢ㄦ埛閫夋嫨鏆傜紦锛?鏈疄鐜版垨閮ㄧ讲銆傜幇瀛?SQLite `/root/.opensandbox/opensandbox.db` 蹇収琛ㄤ负绌猴紝
鏁版嵁搴撹矾寰勬病鏈夋寔涔呭寲鍗枫€傜缉瀹瑰墠鏈浠?鍚堝苟琚Щ闄?Pod 鐨勭鏈?SQLite锛屼篃鏈‘璁?鍏朵腑璁板綍鏁帮紱涓嶈兘澹扮О鍘嗗彶鍏冩暟鎹凡姹囧悎鎴栧畬鏁翠繚鐣欍€侾od 閲嶅缓鎸佷箙鎬у拰澶氬壇鏈粛鏈獙鏀躲€?
Postman MCP 宸茶繛鎺ュ苟瀹屾垚缁勭粐鍐呴泦鍚堝彂鐜帮紱鏈壘鍒?OpenSandbox 闆嗗悎锛屾湭淇敼鏃㈡湁
浜戠闆嗗悎銆傚疄闄呮帴鍙ｆ墽琛屼娇鐢ㄦ柊澧炴湰鍦?Postman 闆嗗悎鍜?Newman 6.2.1锛?
| 妫€鏌?| 缁撴灉 | 璇佹嵁杈圭晫 |
| --- | --- | --- |
| health銆丱penAPI 蹇収璺緞/202銆佺己 key銆佹棤鏁?key | 4 璇锋眰銆? 鏂█閫氳繃 | 鏈湴 Newman锛涗笉鏄?MCP 鐩存帴璇锋眰鎵ц |
| 宸查壌鏉冭繃婊ゅ垪琛ㄣ€佺己澶卞揩鐓с€侀潪娉?page/pageSize銆侀潪娉?snapshotType銆佺己澶辨仮澶嶆ā鏉?| 6 椤归€氳繃锛?00/404/422 绗﹀悎棰勬湡 | Pod 鍐呭疄闄?HTTP锛沰ey 鍙湪杩涚▼鍐呰鍙栵紝鏃犲嚟鎹鍑?|
| 鍗?Pod health/endpoint | 200锛屼竴涓?Ready endpoint | 鏈垱寤烘垨鎭㈠ VM |

鏈€鍒濋€氳繃 Service 寤虹珛鐨勮浆鍙戦€夋嫨浜嗛殢鍚庣缉瀹圭Щ闄ょ殑 Pod锛岀涓€娆?Newman 鍥?ECONNREFUSED 澶辫触锛涗繚鐣欏け璐ユ姤鍛婏紝閲嶆柊杞彂鑷冲墿浣?Pod 鍚庨噸璺戦€氳繃銆?杩愯鍣ㄤ笉缁ф壙绂佺敤 TLS 鏍￠獙鐨勭幆澧冭鐩栥€傝繙绔?job 缁撴潫鍚庢浘鍙戠幇 kubectl 瀛愯繘绋?浠嶇洃鍚紱鏍稿瀹屾暣鍛戒护鍚庝粎缁撴潫鑷缓 PID 951793锛屽苟鍗曠嫭澶嶆煡绔彛閲婃斁銆?
鏈湴琛ラ綈鏅€氭ā鏉跨己闀滃儚鐨勬樉寮忔嫆缁濓細RED 涓?AttributeError锛孏REEN 涓?ValueError 涓旀棤 runtime 鍐欏叆銆備慨姝?NoReturn銆乷ptional narrowing銆乨atetime
overload 鍜岄粯璁ゅ垎椤佃皟鐢ㄧ殑绫诲瀷澹版槑锛屼笉鏀瑰彉 VM 闂ㄧ銆佸叕鍏?wire schema 鎴?Rootfs 鍚堝悓銆傚畾鍚?**228 passed**锛汼erver 鍏ㄥ **1475 passed銆? skipped銆?28 warnings**銆備簲涓揩鐓ф簮鏂囦欢 Pyright **19鈫? errors**锛涙鍓嶈緝瀹界殑鍏枃浠?鑼冨洿浠?**43 errors**锛屾湭澹版槑鍏ㄩ儴绫诲瀷妫€鏌ラ€氳繃銆傝寖鍥?Ruff 涓?diff 妫€鏌ラ€氳繃銆?鏈樁娈电嫭绔嬪彧璇讳唬鐮佸鏌ユ湭鍙戠幇鍙‘璁?Critical/Important 闂锛涘鏌ユ病鏈夐噸璺?Newman/TLS 寮傚父璺緞銆侱ocs 鏋勫缓閫€鍑?0锛?7.81s锛屼粛鏈夋棦鏈?chunk-size 璀﹀憡銆?
219 浠嶈繍琛屾棫闀滃儚 `osep0015-b1a41298-local`锛屾湰鍦颁慨澶嶅皻鏈儴缃层€傚疄闄呴厤缃姞杞?锛堝惈鐜瑕嗙洊锛夌‘璁?API key 宸查厤缃€乂M create/restore 鍧?false锛涗粎鐩存帴瑙ｆ瀽
TOML 浼氭紡鎺夌幆澧冩敞鍏ョ殑 key锛屼笉鑳芥嵁姝ゅ垽鏂湭鍚敤閴存潈銆?21 containerd 浠嶄负
PID 925179銆丯Restarts=2銆佸惎鍔ㄦ椂闂?18:33:52锛屾湭鍑虹幇鏈樁娈垫柊澧為噸鍚€?
璇佹嵁鐩綍 `.tmp-osep0015/verification-20261116/`锛?`single-pod-remote-evidence.json`銆乣postman-read-only.newman.json`銆?`postman-read-only-before-reconnect.newman.json`銆乣template-image-red.log`銆?`p1-typing-tests.log`銆乣server-full-single-pod.log`銆乣p1-typing-after.json`銆?`p1-broader-types-current.json`銆備娇鐢ㄦ柟娉曡
[Postman 鎺ュ彛楠岃瘉](/reference/osep-0015-api-validation)銆?
涓嬩竴浼樺厛绾т粛鏄?P0 涓婃父鍗忚闃诲涓庢爣鍑?Pod 鐪熷疄鎭㈠锛氫笉鍐嶅悜鍏变韩 221 鍙?checkpoint锛?鍏堝湪涓撶敤鍙攢姣佽繍琛屾椂楠岃瘉姝ｇ‘鐨勪笂娓?binding銆侽penSandbox 鍚庣画浠嶉渶鐪熷疄鑳藉姏/BOM
鍏佽鍒楄〃銆乤gent/archive/CRI restore銆侀鐑?lease/浜插拰銆佸師瀛?restore/delete 鍜?娑堣垂鑰呴獙鏀躲€傚崟 Pod 鍙婁互涓婃帴鍙ｉ€氳繃涓嶈〃绀鸿繖浜涘姛鑳藉畬鎴愩€?
## 宸蹭慨澶嶅強璇佹嵁杈圭晫

| 鑼冨洿 | 宸插畬鎴愬唴瀹?| 楠岃瘉 |
| --- | --- | --- |
| 婧愮姸鎬佹牎楠?| 瑙ｅ寘寮傛鏈嶅姟閫傞厤鍣紝Running 婧愭纭繘鍏?snapshot runtime | Server 鍥炲綊锛涙鍓嶇嫭绔?canary 鐨?live HTTP |
| 鎭㈠鍑嗗叆 | fresh CR 璇诲彇銆乁ID/generation/observedGeneration銆佸畬鏁?artifact/fingerprint/璧勬簮鏍￠獙 | 鏈湴鎺у埗闈㈡祴璇?|
| Pod 鎷撴墤 | VM restore 鍗曚富瀹瑰櫒锛屾棤 execd init銆乿olume銆乭ost namespace銆侀澶栬澶囷紱缁ф壙 runtimeClass | 鏈湴娓叉煋鍜屾嫆缁濇祴璇?|
| 鐢熷懡鍛ㄦ湡 | 鍛ㄦ湡鏈夐檺鍒嗛〉瀵硅处銆乻hutdown 鍋滄銆佹殏鏃惰鍙栧け璐ヤ笉璇啓缁堟€併€佸垹闄ょ瓑寰?CR 娑堝け | 鏈湴鏈嶅姟鍜?repository 娴嬭瘯 |
| 韬唤缁戝畾 | 鍙湁褰撳墠 create 杩斿洖鎵嶈兘棣栨缁戝畾 UID锛涘揩閫?Ready 鍜屽け璐ュ垱寤哄潎淇濈暀鏈夋晥韬唤 | 鏂板韬唤鍥炲綊 |
| 鏇挎崲瀵硅薄淇濇姢 | 鏃?Ready/Creating 璁板綍涓嶈兘閲囩敤鍚屽悕 CR锛涘悓鍚嶅璞℃敼涓?Rootfs 涔熶笉鑳界粫杩?VM 鍒犻櫎韬唤鏍￠獙 | 鏂板鍒涘缓/瀵硅处/鍒犻櫎鍥炲綊 |
| 寮傛 API | 鍚屾 repository/CR 璇诲彇鍦ㄧ嚎绋嬩腑鎵ц锛屼笉闃诲浜嬩欢寰幆 | 鏈湴寮傛鍥炲綊 |
| 鑳藉姏闂ㄧ | 鍏」 live 璇佹嵁銆佸畬鏁?BOM/archive銆佸唴瀛樿繛缁€у拰鐙珛韬唤鐨勭粨鏋勬牎楠?| 鏈湴 Go 娴嬭瘯锛涗笉鏄湡瀹炶繍琛屾椂 canary |
| 婧愬噯鍏ワ紙鏈澧為噺锛?| fresh BatchSandbox/瀹為檯 Pod銆佸綋鍓?owner UID銆佺簿纭厤缃殑 RuntimeClass 鍒嗙被銆乂M 绫诲瀷/鎷撴墤鎷掔粷銆丷ootfs 姹犲垎閰嶆鏌ャ€佹棫璧勬簮鍚嶅吋瀹瑰拰鍚屽悕 CR 鍚堝悓鍐茬獊妫€鏌?| 鏂板 51 椤?source 娴嬭瘯锛沠actory 鏂板 3 椤?|

姝ゅ墠 Server 鍥炲綊涓?**1379 passed, 1 skipped, 28 warnings**銆?韬唤/鏈嶅姟/Kubernetes snapshot 瀹氬悜鍥炲綊涓?**82 passed**銆?淇敼鏂囦欢鐨?Ruff 鍜?`git diff --check` 閫氳繃銆?`make -C kubernetes test-vm-capability` 閫氳繃锛屽彧璇佹槑璇佹嵁妯″瀷鐨勬牎楠岃涓恒€?Docs 鏋勫缓閫氳繃銆傛渶鏂?scoped Pyright 浠嶆湁 62 涓敊璇紝灏氭湭閫氳繃锛涗笉灏?pytest 鎴?Ruff 閫氳繃琛ㄨ堪涓哄叏閮ㄩ潤鎬佹鏌ラ€氳繃銆傜被鍨嬮敊璇棩蹇椾负
`.tmp-osep0015/verification-20261116/pyright-final.log`銆?
鏈湴瀹屾暣娴嬭瘯杈撳嚭淇濆瓨鍦ㄥ伐浣滄爲
`.tmp-osep0015/verification-20261116/server-full-final2.log`銆?
## P1 鏂板锛氶缃?execd 婧愬垱寤轰笌鍋ュ悍鍑嗗叆

鏂板鏄惧紡 `extensions["bootstrap.execd.mode"]="preinstalled"`锛屼粎鏀寔閰嶇疆浜?Firecracker RuntimeClass 鐨?Kubernetes BatchSandbox銆傜渷鐣ユ垨鎸囧畾 `init` 淇濇寔
鍘熷畨瑁呮祦绋嬶紱涓嶅吋瀹圭殑鍚庣銆佹睜銆佹仮澶嶃€佸嵎銆佺綉缁?sidecar銆佸嚟鎹唬鐞嗐€侀殧绂汇€?Windows 鍜岃澶囪姹傚湪 PVC/宸ヤ綔璐熻浇鍐欏叆鍓嶈鎷掔粷銆傚悎骞跺悗鐨勬ā鏉垮啀娆￠獙璇併€?
棰勭疆婧愪繚鎸佹甯?bootstrap銆乪ntrypoint銆佺幆澧冨拰璧勬簮锛屽幓鎺?execd init銆?emptyDir/mount锛屽苟鍏抽棴 service-account token 鑷姩鎸傝浇銆俥xecd `/ping`
readiness 鏀寔鏄惧紡 token锛沄M 蹇収婧愬噯鍏ュ悓鏃惰姹傚疄闄?Pod 涓?Running 鍜?Ready锛孯ootfs 浠嶄繚鐣欏師鏉ョ殑 Running 妫€鏌ャ€俁eady 鐩稿叧 RED 涓?5 failed /
2 passed锛孏REEN 瀹氬悜涓?119 passed銆?
鏈€缁堝畬鏁?Server 鍥炲綊 **1474 passed, 1 skipped, 28 warnings**锛汸ython SDK
adapter 鏂囦欢鐨?**11 椤?*鍥炲綊閫氳繃銆傛柊澧炴墿灞曟牎楠屻€佹簮鍑嗗叆妯″潡 Pyright 涓?**0 errors**锛屾敼鍔ㄨ寖鍥?Ruff 閫氳繃锛涗笉娓呴櫎鍓嶆枃璁板綍鐨勬洿骞胯寖鍥?62 涓被鍨嬮棶棰樸€?鏈 source spec 浠呭鍔犳棦鏈?opaque extensions 鐨勮鏄庯紝wire schema 鏈彉锛?鏈绉板叏閮ㄨ瑷€ SDK/CLI 宸查獙鏀躲€?
瀹為檯鏋勫缓浜嗘湰鍦?Linux execd銆乻upervisor 鍜屾簮闀滃儚锛岄暅鍍?ID 涓?`sha256:3e28abdfae72123399e92833cbc8a54b396609e3ea921475e08853e35f588f8a`銆?杩欐槸鏈湴 image ID锛屼笉鏄凡鍙戝竷鐨?registry manifest digest銆傛病鏈?push銆?鍗曟鏈満 Docker 鍐峰惎鍔ㄥ埌璁よ瘉 `/ping` 涓?**1.165 绉?*锛岃繑鍥?200锛涙湭璁よ瘉
杩斿洖 401锛沗POST /command` 杩斿洖 200锛屽寘鍚?`OSEP0015_SOURCE_OK` 鍜?`execution_complete`銆傛墽琛屽悗 ping 浠嶆甯搞€佹棤鎸傝浇锛屾湰娆″鍣ㄥ凡鍒犻櫎銆?杩欎笉鏄?VM checkpoint/restore銆?19/221 瀹炴祴鎴栨€ц兘鍩虹嚎銆?
璇佹嵁鍦?`.tmp-osep0015/verification-20261116/`锛?`preinstalled-server-full-final.log`銆乣preinstalled-source-ready-red.log`銆?`preinstalled-source-ready-green.log`銆乣preinstalled-sdk-file.log`銆?`preinstalled-pyright-final.log`銆乣preinstalled-local-smoke.json`銆?`preinstalled-assets-build.log`銆乣preinstalled-source-build.log`銆?Go 涓嬭浇棣栨瓒呮椂鍚庢崲鐢ㄤ緷璧栦唬鐞嗭紱鏈湴 Docker 浣跨敤 legacy builder锛屽垵娆?涓存椂 assets Dockerfile 鐨?`COPY --chmod` 涓嶅彈鏀寔锛屾敼涓烘櫘閫?COPY 鍚庢瀯寤?鎴愬姛锛屾渶缁堟簮 Dockerfile 鐢?RUN 璁剧疆鎵ц鏉冮檺銆備笂娓哥粍浠舵簮鐮佹湭鍙樸€?
鏈樁娈垫病鏈夎繙绔搷浣滄垨閮ㄧ讲锛孷M 寮€鍏虫湭鏀广€傛寜鐢ㄦ埛瑕佹眰鍦ㄦ姤鍛婁繚瀛樸€佹鏌ュ畬鎴?鍚庢殏鍋滐紝渚涢噸鍚湇鍔″姞杞?Postman MCP銆傛仮澶嶆椂鍏堟鏌?Postman 宸ュ叿鍙敤鎬э紝
缁х画 BOM/handler 鍏佽鍒楄〃銆佸叡浜?repository 鍜屽師瀛愬紩鐢ㄤ繚鎶わ紱P0 runtime
鍗忚闃诲浠嶅瓨鍦紝绂佹鍦ㄥ叡浜?221 鍐嶅彂 checkpoint銆?
## 姝ゅ墠 P1 鏈湴淇

淇鍓嶆祴璇曡瘉鏄庯細VM 婧愮渷鐣?snapshotType 浼氭彁浜?Rootfs CR锛岄殢鍚庤繘鍏ユ櫘閫?committer銆傚綋鍓嶅湪鎻愪氦鍓嶆煡璇㈠疄闄?Pod 鐨?RuntimeClass锛屽苟鎸夋棦鏈?`secure_runtime` 鐨勭簿纭厤缃垎绫伙紱VM 婧愯姹?Rootfs銆佹櫘閫氭簮璇锋眰 VM銆佹湭鐭?RuntimeClass 鍧囦笉鎻愪氦 CR銆傛簮璇诲彇澶辫触涔熶笉鍥為€€ Rootfs銆俈M 寮€鍏冲叧闂粛浼樺厛
鎷掔粷鏄惧紡 VM 璇锋眰銆?
婧?Pod 蹇呴』灞炰簬褰撳墠 BatchSandbox UID锛沄M 婧愯繕瑕佹眰涓€涓?Running Pod銆佷竴涓?涓诲鍣紝鏃?init/ephemeral 瀹瑰櫒銆佸嵎銆佺洿閫氳澶囥€乸rivileged 鎴栧叡浜懡鍚嶇┖闂淬€?妯℃澘澹版槑涓嶈兘浠ｆ浛瀹為檯 Pod銆俁ootfs 姹犳簮鎸夊綋鍓?allocation 鍜?Pool UID 鏍￠獙锛?涓嶅皢鍏朵粬姹犳垚鍛樼撼鍏ユ湰娆℃簮銆傛棫 `sandbox-<id>` 璧勬簮浣跨敤鐪熷疄 CR 鍚嶆彁浜わ紝淇濈暀
鍘熷澶?source ID锛涢噸澶嶅垱寤烘嫆缁濈被鍨嬨€乺untimeClass 鎴?source 涓嶄竴鑷寸殑 CR銆?
鏈瀹屾暣 Server 娴嬭瘯涓?**1433 passed, 1 skipped, 28 warnings**锛屽畾鍚戝洖褰?**170 passed**銆傛柊澧?source 妯″潡鐨?Pyright 涓?**0 errors**锛涙暣涓垎鏀殑
绫诲瀷妫€鏌ュ皻鏈畬鎴愶紝涓嶈兘灏嗚鍗曟ā鍧楃粨鏋滃綋鎴愭鍓?62 椤圭被鍨嬮棶棰樺凡淇銆?Ruff銆乨iff 妫€鏌ュ拰 Docs 鏋勫缓閫氳繃銆傛棩蹇楋細`source-server-full.log`銆?`source-focused-final2.log`銆乣source-pyright-final.log`銆乣source-docs-build.log`锛?鍧囦綅浜庝笂杩?evidence 鐩綍銆?
杩欎粛鏄帶鍒堕潰鍑嗗叆淇锛歚secure_runtime` 鍙兘鍒嗙被锛屽皻鏈缓绔嬬粡瀹炴祴鐨?BOM/
handler 鑳藉姏鍏佽鍒楄〃锛屼篃鏈В鍐虫彁浜ゅ悗 source 琚浛鎹㈢殑 agent 浜屾鏍￠獙銆?姝ゅ墠璇ラ樁娈电殑鑷姩绫诲瀷閫夋嫨銆侀缃?execd 婧愬垱寤哄叆鍙ｃ€佸叡浜?repository 鍜屾仮澶?
鍒犻櫎鍘熷瓙淇濇姢鍧囨湭瀹屾垚锛涢缃簮鍏ュ彛鐜板凡鎸変笂鑺傝ˉ榻愭湰鍦拌瘉鎹€備繚鎸佹棦鏈夌渷鐣ョ被鍨?榛樿 Rootfs 鍜岀幇鏈?HTTP 鐘舵€侊紱VM 婧愮渷鐣ョ被鍨?杩斿洖澶辫触锛屼笉鑷姩鏀瑰彉鍏叡 API 鐨勯粯璁よ涔夈€傛湰娆℃湭杩涜杩滅鎿嶄綔鎴栭儴缃层€?
## 2026-11-16 鐜板満 P0 閲嶆祴

鍦?`node-221` 鍒涘缓浜嗗甫鍞竴鏍囩鐨勪复鏃跺懡鍚嶇┖闂?`osep0015-runtime-20261116-1830`锛屽彧杩愯涓€涓?`kata-fc`銆佸崟瀹瑰櫒銆?`restartPolicy=Never` 鐨勬祴璇?Pod銆侾od UID 涓?`f3767661-8c3d-49a6-95f1-11c6d9d8aa4f`锛屽鍣?ID 涓?`6a5ed44962c1e046a3fdff1da67d8a2b2ea9930021447467be4556b8fbfe6306`銆?鍐呭瓨闅忔満 nonce銆佸唴瀛樿鏁板櫒鍜岀鐩樻棩蹇楁帰閽堝潎宸插惎鍔紱鏈湴鎺㈤拡娴嬭瘯涓?2/2 閫氳繃锛岃瘉鏄庡喎鍚姩涓嶄細澶嶇敤 nonce锛屾棩蹇楀啓鍏ュけ璐ヤ笉浼氭帹杩涘唴瀛樿鏁般€?
閫氳繃鐜版湁 `ctr` checkpoint 瀹㈡埛绔彂璧疯姹傚悗锛宍node-221` 鐨?containerd
鍦?2026-11-16 18:33:47锛圓sia/Shanghai锛夎繘鍏?panic锛?`reflect: call of reflect.Value.IsNil on string Value`銆傚爢鏍堜綅浜?`Tasks.Checkpoint` 鐨?protobuf 瑙ｇ爜璺緞锛岄殢鍚?systemd 鑷姩閲嶅惎
containerd锛坄MainPID` 浠?326510 鍙樹负 925179锛宍NRestarts=2`锛夈€傛病鏈夌敓鎴?checkpoint archive锛屾祴璇?Pod 閫€鍑虹爜涓?137锛宻ource continuity銆乤rchive銆?restore 鍜?execd continuity 鍧囨湭閫氳繃銆傛娆℃病鏈夋墽琛?containerd 閲嶅惎鍛戒护銆?
绂荤嚎鍗忚棰勬璇诲彇閮ㄧ讲鍒嗘敮鐨勭敓鎴愭枃浠跺悗寰楀埌锛?`CheckpointTaskRequest` 鐨?descriptor 鎶?field 3 瀹氫箟涓?`options Any`锛?Go struct 鍗存妸 field 3 瀹氫箟涓?`criu_state string`锛孏o 鐨?`options` 浣嶄簬
field 4銆侽penSandbox 鏂板绂荤嚎 `protocol_preflight.py <tasks.pb.go>`锛屽璇?鏂囦欢杈撳嚭 INCOMPATIBLE銆侀€€鍑虹爜 1锛涢厤濂?`test-vm-protocol-preflight` 鐨?6 椤瑰崟娴嬮€氳繃銆傝宸ュ叿灏氭湭鎺ュ叆鐢熶骇 agent锛屼笉鑳芥妸鍗曟祴閫氳繃瑙嗕负杩愯鏃朵慨澶嶃€?瀹冨彧璇诲彇鐢熸垚鏂囦欢锛屼笉淇敼 containerd/Kata 婧愮爜銆?
澶嶆牳 Obsidian 鍚庣‘璁?2026-11-12 鐨?Phase 0 鎶ュ憡宸叉湁鍚岀被 panic銆傛湰娆″湪
鍏变韩鑺傜偣閲嶆祴鍓嶆病鏈夊厛澶嶆牳璇ヨ褰曪紝鏄墽琛屽け璇紱鍚庣画鍏堝仛绂荤嚎鍗忚鏍告煡锛屽湪
涓撶敤鐜瀹屾垚淇楠屾敹鍓嶇姝㈠悜鍏变韩 221 鍐嶅彂 checkpoint 璇锋眰銆?
娓呯悊瀹屾垚鍚庯紝涓存椂鍛藉悕绌洪棿銆丳od銆佹帰閽堝拰鑴氭湰鍧囧凡鍒犻櫎锛?21 containerd 褰撳墠
涓?active锛?19/221 鑺傜偣鍧囦负 Ready銆傚熀绾挎瘮瀵逛腑 48 涓師鏈?Pod 鐨?UID銆佸鍣?ID銆侀暅鍍忓拰閲嶅惎鏁颁繚鎸佷竴鑷达紱涓や釜 default/daemonset-license 涓存椂 Pod 鐨?鍋滄浜嬩欢涓?18:29:15/16 CST锛屾棭浜庢祴璇曟簮鍒涘缓锛?8:30:58锛夊拰 checkpoint
璇锋眰锛?8:33:47锛夛紱涓嶈兘鎹璇村畠浠棭浜庡垵濮?inventory銆?
## 18:14鈥?8:24 姝ゅ墠鍙澶嶆牳

鐜板満閲囬泦鏃堕棿涓?**2026-11-16 18:14鈥?8:24锛圓sia/Shanghai锛?*銆?
| 椤圭洰 | 鐜板満缁撴灉 | 褰卞搷 |
| --- | --- | --- |
| SandboxSnapshot CRD | spec 浠呭惈 sandboxName锛宻tatus 缂哄皯 VM artifact/鎸囩汗/璧勬簮瀛楁 | 涓嶆帴鍙楁湰鍦?VM 鍚堝悓 |
| BatchSandbox CRD | 鏃?restoreFromSnapshot | 涓嶈兘鎻愪氦瀹屾暣鎭㈠鍚堝悓 |
| Controller | v0.2.0锛?/1 Ready | 灏氭湭閮ㄧ讲鏈湴 VM 鎺у埗闈?|
| Server | 涓ゅ壇鏈紝2/2 Ready锛岄暅鍍?osep0015-b1a41298-local | 涓嶅寘鍚湰杞慨澶?|
| Server VM 寮€鍏?| 涓ゅ壇鏈?create/restore 鍧?false | 淇濇寔鍏抽棴 |
| Repository | 鍚?Pod 浣跨敤 /root/.opensandbox/opensandbox.db锛屾棤鍏变韩鏁版嵁搴撳嵎 | 璺ㄥ壇鏈竴鑷存€ф湭婊¤冻 |
| Live HTTP | 涓ゅ壇鏈?/health 鍧?200锛涗笉瀛樺湪 snapshot GET 鍧?404 SNAPSHOT::NOT_FOUND | 浠呭熀纭€ API 鍙敤鎬ц瘉鎹?|
| 221 containerd | 60eef96af088d1da13a637d12ef4b09bade798da | 涓庢湰鍦伴儴缃插垎鏀?HEAD 涓€鑷?|
| 221 Kata | 4.1.0 / 2450dcac1e2856f508c57c77a3eb90ea28f26269 | 涓庢湰鍦伴儴缃插垎鏀?HEAD 涓€鑷?|
| 221 Firecracker | 1.12.1 | 宸茶鍙栫増鏈?|
| handler / snapshotter | kata-fc / devmapper锛涗笉瀛樺湪 kata-fc-restore-canary | 鏍囧噯 Pod restore 鎺ュ叆浠嶆棤鐜板満璇佹嵁 |
| containerd 杩涚▼ | 褰撴椂 MainPID 326510锛屽惎鍔ㄦ椂闂?2026-11-12 10:52:38 CST | 璇ュ彧璇婚樁娈垫湭鍙樺寲锛涘悗缁?panic 鍙婃柊 PID 瑙佷笂鏂?|

鏈湴鍙纭 containerd 鍒嗘敮涓?`bocloud/snapshot-v0.1`锛孠ata 鍒嗘敮涓?`bocloud/vsockfs-share-v1`锛屾湭鏀瑰姩涓よ€呮簮鐮併€傜幇鏈?restore intent 鍚堝悓瑕佹眰涓撶敤
handler锛涚己灏戦厤缃拰鐪熷疄杩炵画鎬ц瘉鎹椂锛屼笉鑳戒粎鎶?checkpoint image 濉叆 Pod
灏卞０绉板畬鎴愭仮澶嶏紝涔熶笉鑳介€氳繃缁曡繃 CRI 浠ｆ浛鏍囧噯娌欑楠屾敹銆?
鏀跺熬姣斿鏃讹紝鍒濆 50 涓?Pod 涓湁涓や釜 default/daemonset-license 涓存椂 Pod
宸蹭笉瀛樺湪锛涘叾浣?48 涓?Pod 鐨?UID銆乮mageID銆乺estartCount銆佽妭鐐瑰拰 phase 鍧囨湭鍙樺寲銆?璇ラ樁娈垫墍鏈夎繙绔搷浣滈兘鏄煡璇㈠拰鍙 HTTP锛屾湭鎵ц鍒犻櫎锛涗笉鑳芥嵁姝ゆ妸鏁翠釜闆嗙兢鎻忚堪鎴?鈥滄墍鏈?Pod 鍧囨湭鍙樺寲鈥濄€?
鏇村 BOM 涓庣幇鍦虹害鏉熻 [杩愯鏃剁粦瀹氳褰昡(/reference/vm-snapshot-runtime-binding)銆?
## 鏈畬鎴愰」涓庝慨澶嶉『搴?
| 浼樺厛绾?| 鏈畬鎴愬唴瀹?| 寤鸿 |
| --- | --- | --- |
| P0 | 鏍囧噯 Pod 鐨勭湡瀹?checkpoint-and-continue銆乤rchive-only restore銆佺嫭绔嬭韩浠藉拰閲嶅惎璇佹嵁锛涘綋鍓嶉鍏堣 `Tasks.Checkpoint` protobuf 瑙ｇ爜 panic 闃诲 | 瀵归綈骞堕噸鏂扮敓鎴?containerd checkpoint API binding锛屽湪涓撶敤鍙攢姣佽繍琛屾椂鍏堥獙璇侊紱鍏变韩 221 绂佹鍐嶆鍙戦€佷細瑙﹀彂 panic 鐨勮姹?|
| P1 | BOM/handler 鑳藉姏鍏佽鍒楄〃銆佺己鐪佺被鍨嬭嚜鍔ㄩ€夋嫨銆丠TTP 鍚堝悓宸紓锛涢缃簮鐨勭湡瀹?VM 閮ㄧ讲楠屾敹 | 绫诲瀷閿欓厤銆佸疄闄呮簮鎷撴墤鍜岄缃?execd 鏈湴婧愯矾寰勫凡淇锛涗笅涓€姝ヨˉ鐪熷疄鑳藉姏鍏佽鍒楄〃锛屽鐓?source spec/SDK 鏀跺彛骞惰褰曞吋瀹瑰奖鍝?|
| P1 | 鐢ㄦ埛鎺堟潈鍚?Server 宸蹭负鍗?Pod锛汼QLite 鏃犳寔涔呭嵎锛孭od 閲嶅缓鎸佷箙鎬у拰鏈潵璺ㄥ壇鏈竴鑷存€у皻鏈В鍐?| 鍏堟牳瀹炲苟琛ラ綈鍗?Pod 鎸佷箙鍖栵紱鍏变韩鍚庣鏂规鏆傜紦锛屾仮澶嶅鍓湰骞跺紑鏀惧墠椤诲彟琛屽疄鐜板拰楠岃瘉锛涗笉鎶?NFS SQLite 褰撹В鍐虫柟妗?|
| P1 | 绾夸笂 CRD/controller 涓庢湰鍦板悎鍚屼笉涓€鑷?| 鍦ㄨ兘鍔涢棬閫氳繃鍚庡噯澶囧吋瀹圭殑 OpenSandbox CRD/controller 閮ㄧ讲锛涗笉鑳芥妸 schema 鍗囩骇褰撲綔鐪熷疄鎭㈠鎴愬姛 |
| P2 | checkpoint-agent銆乤rchive 瀵煎嚭銆丼3/GCS銆佺湡瀹?CRI restore/execd 鍋ュ悍妫€鏌?| 渚濊禆 P0 鍐荤粨鐨勭湡瀹?API binding 瀹炵幇锛涘綋鍓?Mock 涓嶈鏁版嵁闈㈤獙鏀?|
| P3 | WarmMapping銆乧ontent lease銆佹寚绾瑰吋瀹归€夌偣銆佽法鑺傜偣鎭㈠ | 鍦?P2 瀹屾垚鍚庡疄鐜帮紱鑷冲皯涓ゅ彴鍏煎鑺傜偣楠岃瘉锛涢鐑笉寰楀惎鍔?VM |
| P3 | active restore 寮曠敤涓庡垹闄?finalizer 鐨勫師瀛愪繚鎶ゃ€佹畫鐣?artifact 璁板綍 | 鍦ㄥ叡鍚屼覆琛屽寲鐐瑰噯鍏ユ仮澶嶄笌鍒犻櫎锛岃ˉ绔炴€佸拰鎸佷箙娈嬬暀娴嬭瘯 |
| P4 | SDK/CLI/Postman 鍏ㄥ悎鍚屻€佺湡瀹炴€ц兘銆佸彂甯冧笌鍥炴粴楠屾敹 | 鍏堝畬鎴?P0鈥揚3锛屽啀杩愯鍥涙晠浜嬪強娑堣垂鑰呴獙鏀?|

## 鎺ュ彛宸ュ叿涓庡巻鍙茬粨鏋?
鏃╁厛闃舵鐢ㄦ埛宸叉洿鏂颁负浣跨敤 Postman MCP锛屼笉鍐嶄娇鐢?Apifox锛涘綋鏃舵湭鍙戠幇鍙皟鐢?宸ュ叿锛屽洜姝ゆ湭澹扮О宸叉墽琛?Postman銆傞噸鍚繛鎺ュ悗鐨?MCP 鍙戠幇鍜?Newman 瀹為檯鎵ц
瑙佹湰椤?20:06鈥?0:16 鏇存柊锛屽巻鍙茬粨鏋滀笉瑕嗙洊鏈鏂板璇佹嵁銆?
姝ゅ墠 Apifox 杩炴帴鍙彁渚?OAS 鏂囨。璇诲彇宸ュ叿锛屾病鏈夋帴鍙ｆ墽琛屽伐鍏枫€?椤跺眰杩斿洖 `paths: {}`锛泂chema銆乺esponse銆乻ecurity 鐨勪笁涓紩鐢ㄧ储寮曞潎涓?`{}`銆?鍥犳鏈疆涓嶈兘鎶ュ憡鈥淎pifox 鎺ュ彛娴嬭瘯閫氳繃鈥濄€傛湭鍚戝叡浜?Apifox 椤圭洰鍐欏叆鎴栧鍏ュ唴瀹广€?涓婅〃 HTTP 缁撴灉鏉ヨ嚜宸查儴缃?Server 鐨勫彧璇昏姹傘€?
## 鎿嶄綔杈圭晫

姝ゅ墠闃舵鏈慨鏀?containerd/Kata/Firecracker/GPU 缁勪欢锛屾湭閲嶈鐜锛屾湭涓诲姩閲嶅惎鍏变韩
杩愯鏃讹紝鏈垹闄ゃ€侀┍閫愩€乧ordon銆乨rain 鎴栫缉瀹圭幇鏈夋湇鍔°€?0:06 鐢ㄦ埛鏄庣‘鎺堟潈鐨?OpenSandbox Server 2鈫? 渚嬪瑙佹湰椤垫洿鏂般€俢heckpoint 璇锋眰瑙﹀彂鐨?containerd panic 鐢?systemd 鑷姩鎷夎捣锛涜寮傚父鍙婂叾褰卞搷宸插崟鐙褰曪紝涔嬪悗鏈啀娆?鍙戦€?checkpoint 璇锋眰銆?鏈嚜鍔?commit銆乸ush銆佸悎骞舵垨鍙戝竷锛沄M 寮€鍏充繚鎸佸叧闂€?
## 2026-11-16 23:01 缁獙锛氭仮澶?2 Pod 鍚庣殑鍏变韩鍏冩暟鎹竟鐣?
鐢ㄦ埛宸茬‘璁ゆ仮澶嶇幇鏈?OpenSandbox Server 涓?2 Pod锛屽苟缁х画姝ゅ墠鍏变韩鍏冩暟鎹柟妗堛€傛湰娆′粠 `master-219` 鍙纭 Deployment 宸叉垚鍔?rollout锛歚opensandbox-server` 涓?`2/2`锛屼袱涓?Pod 鍧?Ready銆侀噸鍚鏁颁负 0锛屼粛浣跨敤闀滃儚 `osep0015-b1a41298-local`銆?19 涓?221 鐨?containerd 鍧囦繚鎸?active锛涙湰娆℃湭鍙戦€?checkpoint銆佹湭閲嶅惎杩愯鏃躲€佹湭瑙︾涓氬姟 Pod銆?
鍏变韩鍏冩暟鎹唬鐮佺殑鏈湴 focused 楠岃瘉涓?**97 passed, 28 warnings**锛孯uff 涓?`git diff --check` 閫氳繃銆?19 褰撳墠閰嶇疆浠嶆湭鏄惧紡璁剧疆 `[store] type = "kubernetes"`锛岄泦缇や腑涔熸湭瀹夎 `SnapshotRecord` CRD锛涘洜姝ょ嚎涓婁袱鍓湰鐩墠浠嶆槸 SQLite 鍚庣銆傜敱浜庢柟妗堝皻鏈寘鍚巻鍙?SQLite 杩佺Щ锛岀户缁繚鎸佽杈圭晫锛岄伩鍏嶅垏鎹㈠悗宸叉湁蹇収涓嶅彲瑙併€?
璇佹嵁锛歚remote-two-pod-continuation-20261116.json`銆備笅涓€姝ヨ嫢瑕佺湡姝ｅ惎鐢ㄥ叡浜悗绔紝闇€瑕佸崟鐙壒鍑?CRD/RBAC 瀹夎銆佹暟鎹縼绉绘垨鏄庣‘鐨勭┖搴撳垏鎹㈢獥鍙ｏ紝鍐嶆墽琛?Server 閰嶇疆鍙樻洿涓庡弻鍓湰璇诲啓楠屾敹銆?
## 2026-11-17 00:06锛歛gent 鍚堝悓灞傚閲?
OpenSandbox 鏂板 `kubernetes/internal/checkpoint-agent/` 鐨?provider-neutral 鍚堝悓灞傦紝瀹氫箟 `SourceRef`銆乣TargetRef`銆乣ArtifactRef`銆乣OperationIdentity` 鍜?`Claim`锛屽苟瀵?artifact銆丆R UID/generation銆乤gent Pod UID銆乺esourceVersion 涓?claim deadline 鍋?fail-closed 鏍￠獙銆?
鏈閲忛€氳繃 `go test ./internal/checkpoint-agent -count=1`锛屾湭杩炴帴 containerd銆丆RI 鎴栧璞″瓨鍌紝涔熸病鏈変吉閫犵湡瀹?checkpoint銆侾0 runtime wire binding 闃诲浠嶇劧瀛樺湪锛孷M 寮€鍏崇户缁叧闂€? 
## 2026-11-17 00:18锛氭仮澶?2 Pod 鍚庣殑鐜扮綉澶嶆牳

鏍规嵁鐢ㄦ埛纭锛?19 鐨勭幇鏈?OpenSandbox Server 淇濇寔 **2 Pod**锛屽苟缁х画浣跨敤鍏变韩鍏冩暟鎹柟妗堛€傚彧璇诲鏍哥粨鏋滃涓嬶細

- opensandbox-system/opensandbox-server Deployment 涓?2/2/2锛坉esired/ready/updated锛夛紝涓や釜 Pod 鍧?Ready銆乺estartCount=0锛岄暅鍍忎负 deploy.bocloud.k8s:40443/opensandbox/server:osep0015-shared-20261116-local銆?- ConfigMap 鐨?[store] type = "kubernetes" 宸茬敓鏁堬紱snapshotrecords.sandbox.opensandbox.io CRD 瀛樺湪銆?- opensandbox/opensandbox-snapshot-metadata Role 涓?RoleBinding 宸插瓨鍦紝ServiceAccount 涓?opensandbox-system/opensandbox-server锛涗互璇ヨ韩浠芥墽琛?get銆乧reate snapshotrecords 鐨?SSAR 鍧囪繑鍥?yes锛涘綋鍓嶈褰曟暟涓?0銆?- 221 containerd 浠嶄负 active锛孧ainPID 925179銆丯Restarts=2锛涙湰娆℃病鏈夊彂閫?checkpoint 璇锋眰銆?
鏈湴鍥炲綊锛?
- Server 鍏变韩鍏冩暟鎹€佹彁浜ゃ€佹仮澶嶄笌韬唤 focused tests锛?97 passed, 28 warnings锛?- go test ./internal/checkpoint-agent -count=1锛氶€氳繃锛?- controller Snapshot/Restore focused tests锛氶€氳繃锛?- API type tests锛氶€氳繃锛?- Ruff锛氶€氳繃锛沢it diff --check锛氶€氳繃锛堜粎鏈夋崲琛屾牸寮忔彁绀猴級銆?
璇佹嵁锛?tmp-osep0015/verification-20261117/remote-two-pod-shared-metadata-20261117.json銆?
褰撳墠瀹屾垚鐨勬槸鍙?Pod 鍏变韩鍏冩暟鎹帶鍒堕潰涓庣幇缃戞潈闄?閰嶇疆澶嶆牳銆傜湡瀹?VM checkpoint銆乤rchive-only restore銆佹爣鍑?Pod restore銆乪xecd 杩炵画鎬с€乄armMapping/lease 鍜?restore-delete 鍘熷瓙鍗忚浠嶆湭瀹屾垚锛?21 宸茬煡 checkpoint protobuf handler panic 浠嶆槸 P0 闃诲锛孷M gates 缁х画鍏抽棴銆?
## 2026-11-17 00:33锛氳ˉ榻愮渷鐣?snapshotType 鐨勮嚜鍔ㄥ垎绫?
鎸?OSEP-0015 鐨勯粯璁ゅ悎鍚岋紝鐪佺暐 snapshotType 鏃剁敱 Kubernetes 婧?Pod 鐨勫凡閰嶇疆 RuntimeClass 鑷姩鍒ゅ畾 Rootfs 鎴?VMSnapshot銆傛鍓嶅疄鐜版妸鐪佺暐鍊煎浐瀹氭垚 Rootfs锛孷M 婧愪細鍦ㄦ彁浜ゅ墠琚敊璇嫆缁濄€?
鏈浠呬慨鏀?OpenSandbox锛?
- SnapshotCreateSpec 鍏佽 snapshot_type=None 琛ㄧず鑷姩閫夋嫨锛?- 婧愭鏌ヨ鍙?live Pod RuntimeClass 鍚庡啓鍥炶В鏋愮被鍨嬶紱
- 鐪佺暐绫诲瀷鐨?VM 璇锋眰鍦ㄥ垎绫诲悗鍐嶅簲鐢?VM gate锛?- SnapshotRuntimeStatus 鎼哄甫瑙ｆ瀽绫诲瀷锛孲erver 鐨勬彁浜?鐘舵€佸璐﹀皢鍏舵寔涔呭寲锛岄伩鍏嶅叕鍏辫褰曚粛鏄剧ず Rootfs銆?
TDD 涓庡洖褰掞細

- RED锛氭柊澧炶嚜鍔ㄥ垎绫绘祴璇曞厛澶辫触锛岃繑鍥?CAPABILITY_NOT_SUPPORTED锛?- GREEN锛氳嚜鍔ㄥ垎绫绘祴璇?2 passed锛?- source/runtime/service/submission focused suite锛?*143 passed, 28 warnings**锛?- Docker/Flux/factory/restore 鍥炲綊锛?*82 passed, 28 warnings**锛?- Ruff锛氶€氳繃銆?
璇佹嵁锛?tmp-osep0015/verification-20261117/omitted-snapshot-type-auto-classification-20261117.json銆傝繖椤瑰彉鏇村彧鏀跺彛鎺у埗闈㈠悎鍚岋紝涓嶄唬琛ㄧ湡瀹?checkpoint/archive/restore 宸查€氳繃锛?21 鐨?containerd protobuf handler panic 浠嶆槸鏁版嵁闈㈤樆濉炪€?## 2026-11-17 00:43锛氭渶缁堟湰鍦板洖褰掍笌鐜扮綉鍙澶嶆牳

- 鏈湴 server 鍏ㄥ鍥炲綊锛?*1574 passed, 1 skipped, 28 warnings**锛涘揩鐓?source/service focused锛?*98 passed**锛汸ython SDK VM snapshot 鍚堝悓锛?*22 passed**锛沗go test ./internal/checkpoint-agent -count=1` 涓?`go test ./apis/sandbox/v1alpha1 -count=1` 閫氳繃锛汻uff 涓?`git diff --check` 閫氳繃銆?- Kubernetes controller 涓诲浠舵湭鎵ц鍒?specs锛屽師鍥犳槸褰撳墠 Windows 宸ヤ綔绔欑己灏?envtest 浜岃繘鍒讹紝鏃ュ織涓?`\\usr\\local\\kubebuilder\\bin\\etcd executable file not found`銆傝繖灞炰簬楠岃瘉鐜缂哄け锛岄渶琛ラ綈 envtest assets 鍚庨噸璺戙€?- 219 鍙澶嶆牳锛歚opensandbox-system/opensandbox-server` 涓?**2 desired / 2 ready / 2 available**锛屼袱涓?Pod Ready 涓?`restartCount=0`锛涢厤缃负 `[store] type = "kubernetes"`锛沗snapshotrecords.sandbox.opensandbox.io` CRD 瀛樺湪锛汼erver ServiceAccount 鍦?`opensandbox` namespace 瀵?SnapshotRecord 鐨?`get/create` 鍧囦负 `yes`锛涘綋鍓嶈褰曟暟涓?0銆?- 221 鍙澶嶆牳锛歝ontainerd `active`锛孧ainPID `925179`锛宍NRestarts=2`锛宺evision `60eef96af088d1da13a637d12ef4b09bade798da`銆傛鍓?checkpoint protobuf handler panic 浠嶆槸 P0 闃诲锛屾湰杞湭鍐嶆鍙戦€?checkpoint銆?- 鏈浠嶅彧淇敼 OpenSandbox 宸ヤ綔鏍戝拰楠屾敹鏂囨。锛屾湭淇敼 containerd銆乲ata-containers銆丗irecracker 鎴?GPU webhook/controller锛屾湭鎵ц commit銆乸ush銆佸悎骞舵垨鍙戝竷銆?
璇佹嵁锛歚.tmp-osep0015/verification-20261117/final-local-and-remote-20261117.json`銆?

## 2026-11-17 00:59锛氭仮澶嶉敊璇爜鏀跺彛涓庢渶缁堝洖褰?

- 鎸?OSEP-0015 璁捐锛屽皢 VM restore 鐨?SNAPSHOT::RUNTIME_INCOMPATIBLE 浠?HTTP 409 鏀跺彛涓?HTTP 400锛岃鐩栧浐鍖?metadata 涓嶅畬鏁淬€佹樉寮?CPU/memory/runtimeClass 涓嶅尮閰嶄互鍙婅姹?fingerprint 涓嶅尮閰嶏紱SNAPSHOT::NOT_READY 绛夊揩鐓х姸鎬佸啿绐佺户缁繚鎸?HTTP 409銆?
- TDD 璇佹嵁锛氬厛鎶婃仮澶嶅悎鍚屾柇瑷€鏀逛负 400锛屾棫瀹炵幇寰楀埌 7 涓け璐ワ紱闅忓悗淇敼 OpenSandbox server/opensandbox_server/services/snapshot_restore.py锛岃仛鐒︽仮澶嶅浠舵仮澶嶄负閫氳繃銆?
- 鏈湴鏈€缁堥獙璇侊細Server 鍏ㄥ 1574 passed, 1 skipped, 28 warnings锛涘揩鐓ф仮澶?鏈嶅姟/璺敱/鎻愪氦/source 鑱氱劍 194 passed, 28 warnings锛汻uff 閫氳繃锛沢it diff --check 閫氳繃銆?
- Kubernetes controller锛歡o test ./internal/controller/... -count=1 涓函 Go 瀛愬寘閫氳繃锛屼絾涓?internal/controller envtest 鍦?BeforeSuite 鍓嶅け璐ワ紝鍘熷洜鏄?Windows 缂哄皯 \\usr\\local\\kubebuilder\\bin\\etcd锛屽洜姝?36 涓?controller specs 鏈墽琛岋紱琛ラ綈 envtest assets 鍚庨渶閲嶈窇銆?
- 219/221 鐜扮綉鍙鐘舵€佹湭鏀瑰彉锛?19 Server 淇濇寔 2/2 Ready銆丼napshotRecord backend/CRD/RBAC 姝ｅ父锛?21 containerd 淇濇寔 active锛屾湭鍐嶆鍙戦€?checkpoint銆?
- OSEP-0015 鐪熷疄鏁版嵁闈粛涓?P0 Blocked锛?21 宸茬煡 containerd Tasks.Checkpoint protobuf binding panic 灏氭湭淇锛涚湡瀹?checkpoint銆乤rchive/restore銆佹爣鍑?Pod restore銆乪xecd continuity銆乄armMapping/lease 鍜?restore-delete 浠嶆湭楠屾敹銆傛寜绾︽潫鏈慨鏀?containerd/Kata/Firecracker/GPU webhook/controller锛屾湭閲嶅惎鍏变韩 containerd锛屾湭鎵ц commit/push/merge/publish銆?

璇佹嵁锛?tmp-osep0015/verification-20261117/final-local-and-remote-20261117-status-code.json銆?

## 2026-11-17 08:19：继续最终回归（恢复 2 Pod）

- Server 全套回归：1574 passed, 1 skipped, 28 warnings。
- Ruff：All checks passed。
- go test ./internal/checkpoint-agent ./apis/sandbox/v1alpha1 -count=1：通过。
- go test ./internal/controller/... -count=1：纯 Go 子包通过；internal/controller 主包的 36 个 envtest 用例未执行。已补齐 Windows envtest 二进制（etcd.exe、kube-apiserver.exe、kubectl.exe），但控制面启动仍超时，需在可运行的 Linux/WSL 或修复 Windows envtest 进程启动环境后重跑。
- git diff --check：通过。
- 219 只读复核：opensandbox-server 为 2 desired / 2 ready / 2 available，两个 Pod Running/Ready，restartCount=0；snapshotrecords.sandbox.opensandbox.io CRD 存在，当前 SnapshotRecord 数量为 0。
- 221 只读复核：containerd 仍为 active，MainPID 925179，NRestarts=2；现有任务对应 containerd-shim-runc-v2，本轮未发送 checkpoint 请求。
- OSEP-0015 真实 VM 数据面仍未完成：221 之前发现的 Tasks.Checkpoint protobuf descriptor/Go binding 不一致导致 handler panic 仍是 P0；生产 checkpoint-agent、artifact exporter、标准 Pod restore、execd continuity、WarmMapping/lease、restore-delete 原子协议尚未具备可验收实现。

证据：.tmp-osep0015/verification-20261117/final-regression-20261117.json。

## 2026-11-17 08:56：checkpoint-agent 真实 Kata shim 验证

- 新增 `kubernetes/internal/checkpoint-agent` 的 Kubernetes agent 集成：监听 `SandboxSnapshot`，按节点筛选源 Pod，使用 CRI `ListPodSandbox` 获取 Kata Pod sandbox ID，基于 UID/generation 和 agent annotation 做 claim fencing，调用 runtime/v2 TTRPC shim，生成并校验确定性 tar.gz artifact，再回写 CR status。Helm 增加默认关闭的 checkpoint-agent DaemonSet/RBAC；未启用时不改变现有部署。
- 本地验证：`go test ./internal/checkpoint-agent -count=1`、`go test ./... -run '^$' -count=1`、`go build ./cmd/checkpoint-agent`、`helm lint charts/opensandbox-controller`、`git diff --check` 均通过。
- 221 真实验证使用独立临时 namespace、单个 `kata-fc-validation-v4` Pod 和临时文件，未触碰业务 Pod、未重启 containerd。agent 正确解析到 sandbox task ID `1bbed3fe...433c1e` 和 shim socket，并实际到达 Kata shim。
- Kata shim 返回：`snapshot is not supported with vsock filesystem sharing`。该结果归类为 `CAPABILITY_NOT_SUPPORTED`；源 Pod 仍为 Running，containerd 仍为 active，未生成 archive。证据见 [real-checkpoint-agent-20261117.json](../../.tmp-osep0015/verification-20261117/real-checkpoint-agent-20261117.json)。
- 因 221 当前 `bocloud/vsockfs-share-v1` runtime 不提供 checkpoint 能力，真实 archive、标准 Pod restore、execd continuity、WarmMapping/lease 和 restore-delete 原子协议仍未完成验收。修复建议：在专用可销毁 Kata/containerd 环境启用并验证 checkpoint wire/runtime 能力后，再部署 agent 做 archive 与 restore；不要在共享 221 上重启或替换 containerd/Kata。


## 2026-11-17 09:12：最终回归复跑（恢复 2 Pod 后）

本轮在不触碰共享业务 Pod、containerd、Kata、Firecracker 或 GPU webhook/controller 的前提下完成回归。219 的 OpenSandbox Server 保持 `2 desired / 2 ready / 2 updated / 2 available`，两个 Pod 均为 `Running/Ready`、`restartCount=0`；`SnapshotRecord` CRD 存在，当前记录数为 0。221 的 containerd 保持 `active`，`MainPID=925179`、`NRestarts=2`、`ActiveEnterTimestamp=2026-11-16 18:33:53 CST`，本轮没有发送 checkpoint 请求。

本地验证结果：

- `uv run pytest -q`：`1574 passed, 1 skipped, 28 warnings`（36.28s）。
- `uv run ruff check opensandbox_server tests`：`All checks passed`。
- `go test ./internal/checkpoint-agent ./apis/sandbox/v1alpha1 -count=1`：通过。
- `go test ./... -run '^$' -count=1`：全仓编译检查通过。
- `go build ./cmd/checkpoint-agent`：通过。
- `helm lint charts/opensandbox-controller`：1 个 chart 通过，0 个失败。
- `git diff --check`：通过。
- `go test ./internal/controller/... -count=1`：纯 Go 子包通过；主包 envtest 在 Windows `BeforeSuite` 启动 etcd 超时，36 个 spec 未执行，不能记为通过。

221 的只读配置核对显示 `/opt/kata/share/defaults/kata-containers/configuration-fc.toml` 仍为 `vsock_fs_daemon=/opt/kata/bin/diod`、`disable_guest_empty_dir=true`、`emptydir_mode=shared-fs`；`kata-fc`、`kata-fc-validation-v3`、`kata-fc-validation-v4` 都使用 `handler=kata-fc`。因此共享 221 上真实 VM checkpoint 仍受 Kata 当前能力阻塞：此前真实 agent 调用已到达正确 Kata shim，但返回 `snapshot is not supported with vsock filesystem sharing`，并被 OpenSandbox 分类为 `CAPABILITY_NOT_SUPPORTED`。

本轮确认完成：控制面回归、共享元数据双 Pod 基线、checkpoint-agent 合同/构建/Helm 校验、219/221 运行时安全基线。仍未完成或无法在共享 221 验收：真实 VM checkpoint/archive、标准 Pod restore、execd continuity、WarmMapping/lease、restore-delete 原子协议。修复建议保持不变：在专用可销毁的 Kata/containerd 验证环境提供不带 vsock filesystem sharing 的 checkpoint-capable handler，先验证 wire binding 和 runtime 能力，再接通 OpenSandbox archive/restore；在此之前保持 VM gate 关闭。

证据：[final-regression-20261117-rerun.json](../../.tmp-osep0015/verification-20261117/final-regression-20261117-rerun.json)。
## 2026-11-17 artifact/claim final regression

- Review follow-up was completed with RED→GREEN tests. A Snapshot with recorded `SourcePodName` no longer falls back to a replacement Pod when the recorded Pod is missing or not Running; only legacy records without a source Pod name use label discovery.
- Artifact paths now stream digest/size checks and honor cancellation during export, hashing, extraction, and final publication. A single gzip member is required; trailing bytes/concatenated members, truncation, CRC errors, wrong digest/size, traversal, symlinks, and unsupported special files are rejected before restore publication. Tar UID/GID are normalized.
- Fresh checks: Windows `go test ./internal/checkpoint-agent ./apis/sandbox/v1alpha1 ./test/vm_snapshot/... -count=1` passed; WSL/Linux `go test ./internal/checkpoint-agent -count=1` passed; `go vet ./internal/checkpoint-agent`, `go test ./... -run '^$' -count=1`, checkpoint-agent build, docs build, and `git diff --check` passed. Existing docs build chunk-size warning remains.
- Fresh Server regression: `1574 passed, 1 skipped, 28 warnings in 37.00s`; Ruff passed. Initial default-config invocation failed before collection because its `/tmp` SQLite path could not be opened on Windows; the successful rerun used a workspace-local SQLite path in a copied test config. Both logs are retained. Controller envtest remains not a clean pass on Windows because etcd AfterSuite signaling fails.
- Read-only 219/221 evidence at 2026-11-17 10:57 CST: Server `2/2` Ready, restartCount 0; SnapshotRecord CRD present with 0 records; 221 containerd active with MainPID 925179/NRestarts 2; no new checkpoint request. Real VM checkpoint/archive/restore remains BLOCKED by the previously observed Kata `vsock filesystem sharing` capability response.
- Evidence: `.tmp-osep0015/verification-20261117/artifact-stream-final-20261117.json`.

## 2026-11-17 12:28：无共享文件快照链路与生命周期回归

本轮只修改 OpenSandbox。219 线上保持 `2 desired / 2 ready / 2 updated / 2 available`，两个 Server Pod 均 `Running/Ready`、`restartCount=0`；SnapshotRecord CRD 存在，记录数为 0。221 的 containerd 保持 `active`，`MainPID=925179`、`NRestarts=2`，临时任务已精确清理，`/run` 使用率恢复到 1%。

OpenSandbox checkpoint-agent 现在按两类 ID 工作：Pod sandbox ID 只用于计算共享 Kata shim socket，实际 `State/Pause/Checkpoint/Resume` 使用唯一 workload container ID；多容器源 Pod 直接拒绝。运行中的 workload 在 checkpoint 前暂停，只有本次由 agent 暂停的 workload 会在结束时用独立 30 秒恢复 deadline 解冻；已暂停 workload 保持暂停。新增的生命周期测试先 RED 后 GREEN。

在 221 上使用临时的无共享文件 Firecracker 配置和独立 `ctr` 任务完成真实探针：先手工暂停 workload，再通过 runtime/v2 TTRPC checkpoint，耗时约 51.06 秒；源进程的内存 nonce 保持不变，计数器从 3 增长到 6，磁盘日志与计数器一致。删除源任务后，使用 containerd 既有 `Create` + `RestoreFromPath` 恢复独立任务，Create 约 4.60 秒；恢复任务 nonce 相同，计数器继续增长，日志一致。该恢复对象是独立 containerd task，不是 Kubernetes Pod，不能替代标准 Pod restore/execd 验收。

同一快照目录进一步完成确定性 tar.gz 归档和校验解包：归档约 24.75 秒，产物 `134246012` bytes，digest 为 `sha256:28ba2319cc3f4e99f54c25e28a932ac35a4a7d1d3cf659197b8f48e2e5ccb238`；校验解包约 39.11 秒。完整证据见 `D:\BoCloud\Sand_box\opensandbox\.claude\worktrees\osep-0015-vm-snapshot\.tmp-osep0015\verification-20261117\final-regression-20261117-lifecycle.json`。

本地回归：Kubernetes agent/API/验收测试通过；`go vet ./internal/checkpoint-agent`、Kubernetes 全仓编译检查、Server `1574 passed, 1 skipped, 28 warnings`、Ruff、Python SDK 测试、docs build、`git diff --check` 均通过。docs build 保留既有 chunk-size warning。新增的 Make 目标 `test-vm-acceptance-report` 对缺失或 BLOCKED live 证据 fail-closed。

仍不能验收：共享 221 的 `vsock filesystem sharing` handler（生产 agent 先前收到 `CAPABILITY_NOT_SUPPORTED`）、标准 Kubernetes Pod restore、execd continuity、WarmMapping/lease、跨节点、restore-delete 原子协议、S3/GCS live adapter、以及 Windows controller envtest 的干净退出。VM gates 继续关闭。
- `go run ./test/vm_snapshot/cmd/acceptance-report --evidence .../acceptance-live-blocked.json`：按设计返回 exit 1，报告将标准 Pod、WarmMapping/lease、跨节点、重启、GC、删除竞态等缺失证据保持为 BLOCKED/NOT_RUN，未将独立 task 探针冒充完整验收。

## 2026-11-17 active restore reference and delete fencing

- Added `SnapshotRestoreReference` to the shared `SnapshotRecord` model and SnapshotRecord CRD. SQLite and Kubernetes repositories now persist references and update them with CAS semantics.
- VM restore creation on the Kubernetes Server acquires a reference before creating the BatchSandbox; rollback releases it when no workload remains. Sandbox deletion releases the reference after workload deletion. Snapshot deletion returns HTTP 409 while any active restore reference exists, so the snapshot cannot be deleted between restore admission and workload creation.
- Kubernetes SandboxSnapshot delete now maps API 409 to pending cleanup and 429/5xx to runtime unavailable (HTTP 503 at the Server), preserving `Deleting` for retry.
- Verification: focused restore/repository/runtime/service tests passed; full Server suite passed: 1580 passed, 1 skipped, 28 warnings. Ruff passed. Go API package passed; controller envtest remains blocked by the existing Windows etcd startup timeout.
- This closes the metadata-side restore/delete race only. Artifact finalizer/GC, runtime CR UID/generation binding in the restore workload, standard Kubernetes Pod restore, execd continuity, WarmMapping/lease, cross-node restore, and real 221 VM acceptance remain incomplete.
