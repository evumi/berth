# berth-config

读取 Berth 项目 Config 的 Python 客户端，只用标准库（Python ≥ 3.9）。第一次读取拉整份配置，之后从内存读；后台 daemon 线程长轮询保持最新。

> **不要放机密。** Config 对组织成员可读。

```python
import berth_config

berth_config.get("newCheckout", False)          # 用 BERTH_CONFIG_URL / BERTH_CONFIG_TOKEN
berth_config.get_all()
off = berth_config.subscribe(lambda doc: print("changed", doc))

from berth_config import Client, BerthConfigError

with Client(fallback="config.local.json", on_error=lambda e: print(e.code)) as cfg:
    limits = cfg.get("limits", {})
```

`Client(url=None, token=None, fallback=None, timeout=5.0, wait=55, poll=True, min_backoff=1.0, max_backoff=30.0, on_error=None)`

方法：`get(key, default)`、`get_all(keys=None)`、`has(key)`、`digest()`、`version()`、`subscribe(cb)`、`close()`。错误是 `BerthConfigError`，带 `code`、`status`、`retry_after`。

测试：`python3 -m unittest -v`。说明见 [docs/sdk-config.md](../../docs/sdk-config.md)。
