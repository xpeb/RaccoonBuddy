#!/usr/bin/env python3
"""xhx-register — 小浣熊手机号注册（接码 + 浏览器过验证码 + 协议登录/绑设备/落盘）。

链路（每一步都对应线上实测过的接口，见 .workbuddy/memory/2026-12-15.md）：

  1. 疾驰短信取号（卡商引擎 getCardEnginePhone，收到验证码才扣费）
  2. patchright（真实 Chrome + 持久化资料目录）打开登录页 → 点「手机号登录」
     → 勾同意 → 填手机号 → 点「发送验证码」
     阿里云 traceless 验证通过后页面会 POST /api/iam/v1/sms/send，拿到 verification_id
  3. 疾驰轮询 getVerifyCode（5 秒一次，官方限频）
  4. POST /api/iam/v1/auth/login/sms 换 IAM 票
  5. POST /api/web/auth/v1/iam/confirm（不确认的 IAM 票后面每个请求都是 400）
  6. GET  /api/web/auth/v1/user_info → 数字 uid / 昵称 / 注册时间
  7. POST /api/web/auth/v1/devices_current_bind 绑可信设备（不绑就没有每日积分）
  8. 写 auths/<uid>.json（0600，原子替换）→ xhx2api LoadDir 直接入池
  9. finally 释放号码（没收到码不扣费）

为什么必须 patchright + 持久化 Chrome profile：原生 playwright（哪怕有头）
发出的 traceless 验证会被上游风控判无效（400 captcha_token invalid）；
patchright 去掉 CDP 指纹 + 系统 Chrome + 持久化 profile 后，无痕验证直接通过。

用法：
    JCSMS_TOKEN=... uv run --with patchright --with cryptography python \
        tools/xhx-register/register.py --project-id 151688
不传 --code-id 时自动从线路列表里挑「有库存且最便宜」的一条。
token 也可以放在 --env-file（默认 .workbuddy/secrets/jcsms.env，0600，已被 .gitignore）。
"""
from __future__ import annotations

import argparse
import base64
import hashlib
import json
import os
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from datetime import datetime, timezone

ORIGIN = "https://xiaohuanxiong.com"
LOGIN_URL = ORIGIN + "/login?lang=zh&redirect_url=%2F"
REFER_LANDING = "/events/refer"


def login_url_for(invite_code: str = "") -> str:
    """带邀请码的登录页地址：和官网邀请落地页「去注册」按钮的 redirect_url 同构。

    登录页会把 redirect_url=/events/refer?code=<邀请码> 传给 iam/confirm 作为
    invite_code（见官网 chunk 74385 / 2678 的 UZ() 解析逻辑）。
    """
    if not invite_code:
        return LOGIN_URL
    redirect = f"{REFER_LANDING}?code={invite_code}"
    return f"{ORIGIN}/login?lang=zh&redirect_url={urllib.parse.quote(redirect, safe='')}"


def confirm_body_for(invite_code: str = "") -> dict:
    """iam/confirm 的 body：官网登录页在带邀请链接进入时发的就是这一坨归因对象。"""
    if not invite_code:
        return {}
    return {
        "registration_entry": "sms",
        "utm_source": "friend_invitation_action",
        "registration_attribution": {"registration_source": "web", "utm_source": "friend_invitation_action"},
        "invite_code": invite_code,
    }


def desktop_headers(access: str) -> dict:
    return {
        "Authorization": "Bearer " + access,
        "x-client-name": "@raccoon/office-desktop",
        "x-client-platform": "desktop-windows-x64",
        "x-client-version": CLIENT_VERSION,
        "x-client-channel": "official",
    }


def mobile_headers(access: str) -> dict:
    return {
        "Authorization": "Bearer " + access,
        "x-client-name": "@raccoon/office-desktop",
        "x-client-platform": "app-android",
        "x-client-version": "v1.0.3",
        "x-client-channel": "official",
    }
IAM_BASE = ORIGIN + "/api/iam/v1"
AUTH_BASE = ORIGIN + "/api/web/auth/v1"
JCSMS_BASE = "https://www.jcsms.cc"
CRED_KEY = b"senseraccoon2023"  # 登录页内联 config.publicKey（AES-128-CFB 对称密钥）
CLIENT_VERSION = "v1.1.0"  # 与 xhx2api client.go DefaultClientVersion 保持一致
UA = (
    "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36"
)

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))


def log(msg: str) -> None:
    print(f"[xhx-register] {msg}", flush=True)


def now_rfc3339() -> str:
    return datetime.now().astimezone().isoformat(timespec="seconds")


def mask(phone: str) -> str:
    p = str(phone or "")
    return f"{p[:3]}****{p[-4:]}" if len(p) >= 7 else "****"


# ---------------------------------------------------------------- 疾驰短信（jcsms）


class JcsmsError(RuntimeError):
    pass


class Jcsms:
    def __init__(self, token: str, base_url: str = JCSMS_BASE, timeout: float = 20.0):
        self.token = token.strip()
        self.base_url = base_url.rstrip("/")
        self.timeout = timeout

    def call(self, method: str, path: str, form: dict | None = None, query: dict | None = None) -> dict:
        if not self.token:
            raise JcsmsError("缺少 JCSMS_TOKEN（--env-file 或环境变量）")
        url = self.base_url + path
        if query:
            url += "?" + urllib.parse.urlencode({k: v for k, v in query.items() if v not in (None, "")})
        data = urllib.parse.urlencode({k: v for k, v in form.items() if v not in (None, "")}).encode() if form else None
        headers = {"fcToken": self.token, "Accept": "application/json", "User-Agent": UA}
        if data is not None:
            headers["Content-Type"] = "application/x-www-form-urlencoded"
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                return json.loads(resp.read(2_000_000).decode("utf-8", errors="replace"))
        except urllib.error.HTTPError as exc:
            body = exc.read(50_000).decode("utf-8", errors="replace")
            raise JcsmsError(f"HTTP {exc.code}: {body[:200]}") from exc

    def balance(self) -> str:
        r = self.call("GET", "/api/user/balance")
        if r.get("code") != 1:
            raise JcsmsError(f"余额查询失败: {r.get('msg')}")
        return str((r.get("data") or {}).get("money") or "?")

    def pick_store(self, project_id: int, max_price: float = 0.0) -> list:
        """可用线路按价格从低到高；max_price>0 时只保留单价不超过它的线路。"""
        r = self.call("GET", "/api/index/getCodeStoreByProjectId", query={"project_id": project_id, "limit": 100})
        lst = (r.get("data") or {}).get("list") or []
        avail = [x for x in lst if int(x.get("available_number") or 0) > 0]
        if max_price and max_price > 0:
            avail = [x for x in avail if float(x.get("price") or 9e9) <= max_price]
        if not avail:
            raise JcsmsError(f"项目 {project_id} 没有可用卡商线路（max_price={max_price or '不限'}）")
        avail.sort(key=lambda x: float(x.get("price") or 9e9))
        return avail

    def line_price(self, project_id: int, code_id: int) -> float | None:
        try:
            r = self.call("GET", "/api/index/getCodeStoreByProjectId", query={"project_id": project_id, "limit": 100})
            for x in ((r.get("data") or {}).get("list") or []):
                if str(x.get("code_id")) == str(code_id):
                    return float(x.get("price") or 0)
        except Exception:  # noqa: BLE001
            pass
        return None

    def take_phone(self, project_id: int, code_id: int) -> str:
        r = self.call("POST", "/api/user/getCardEnginePhone", form={"project_id": project_id, "code_id": code_id})
        if r.get("code") != 1 or not (r.get("data") or {}).get("phone"):
            raise JcsmsError(f"取号失败(code_id={code_id}): {r.get('msg')}")
        return str(r["data"]["phone"]).strip()

    def take_phone_official(self, project_id: int) -> str:
        """官方引擎取号：POST /api/user/getPhone（只要 project_id，不带 code_id）。"""
        r = self.call("POST", "/api/user/getPhone", form={"project_id": project_id})
        if r.get("code") != 1 or not (r.get("data") or {}).get("phone"):
            raise JcsmsError(f"官方引擎取号失败(project={project_id}): {r.get('msg')}")
        return str(r["data"]["phone"]).strip()

    def poll_code(self, project_id: int, phone: str, timeout: float = 120.0, interval: float = 5.0) -> str:
        """同一号码 5 秒最多查一次；收到失效类文案立刻停（反复查失效号会被暂停 API）。"""
        started = time.time()
        last_msg = ""
        while time.time() - started < timeout:
            r = self.call("POST", "/api/user/getVerifyCode", form={"project_id": project_id, "phone": phone})
            msg = str(r.get("msg") or "").strip()
            if r.get("code") == 1 and re.fullmatch(r"\d{4,8}", msg):
                return msg
            if any(k in msg for k in ("超时", "已释放", "不属于", "重新获取", "失效")):
                raise JcsmsError(f"取码终止: {msg}")
            if msg != last_msg:
                log(f"  等待短信（{int(time.time() - started)}s）: {msg or '无消息'}")
                last_msg = msg
            time.sleep(interval)
        raise JcsmsError(f"取码超时（{int(timeout)}s）")

    def release(self, project_id: int, phone: str) -> bool:
        try:
            r = self.call("POST", "/api/user/releasePhone", form={"project_id": project_id, "phone": phone})
            return r.get("code") == 1
        except Exception as exc:  # noqa: BLE001 — 释放失败只记日志，不掩盖主流程结果
            log(f"  释放号码失败: {exc}")
            return False


class HaozhuError(JcsmsError):
    """豪猪平台（haozhuma.com）返回 code != 0 时的错误。"""


class Haozhu:
    """豪猪接码平台（showdoc.com.cn/haozhuma）旧版 OpenAPI 客户端。

    接口全集（文档 https://www.showdoc.com.cn/haozhuma）：
      GET/POST {base}/sms/?api=login&user=&pass=            -> token（固定值，不用每次都取）
      GET/POST {base}/sms/?api=getSummary&token=            -> money / num
      GET/POST {base}/sms/?api=getPhone&token=&sid=         -> phone（sid=项目ID）
      GET/POST {base}/sms/?api=getMessage&token=&sid=&phone= -> yzm / sms（文档建议 15 秒查一次）
      GET/POST {base}/sms/?api=cancelRecv&token=&sid=&phone= -> 释放号码
      GET/POST {base}/sms/?api=addBlacklist&token=&sid=&phone= -> 拉黑号码（3 分钟没码建议拉黑）
    统一返回 {code: 0|"0"|200 为成功, msg, ...}；字段多放在顶层（phone/yzm/money）而不是 data 里。
    """

    def __init__(self, user: str, password: str, *, base_url: str = "https://api.haozhuma.com", timeout: float = 25.0):
        self.user = str(user or "").strip()
        self.password = str(password or "").strip()
        self.base_url = (base_url or "https://api.haozhuma.com").rstrip("/")
        self.timeout = timeout
        self.token = ""
        self.sid = 0
        # 69454 下有多条对接码（uid），价格不同：虚拟号（171 等）¥3.30、实卡（134 移动）¥7.70（2026-12-15 实测）。
        # ascription: 1=只取虚拟号、2=只取实卡、0=不限；uid_pin: 固定某条对接码（如 69454-M1BPPOY3TH）。
        self.ascription = 0
        self.uid_pin = ""
        self.last_uid = ""

    def _call(self, api: str, **params) -> dict:
        if not self.token and api != "login":
            self.login()
        q = {"api": api, "token": self.token}
        q.update({k: v for k, v in params.items() if v not in (None, "")})
        url = f"{self.base_url}/sms/?{urllib.parse.urlencode(q)}"
        req = urllib.request.Request(url, headers={"User-Agent": UA, "Accept": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                raw = resp.read(500_000).decode("utf-8", errors="replace")
        except urllib.error.HTTPError as exc:
            raw = exc.read(20_000).decode("utf-8", errors="replace")
            raise HaozhuError(f"豪猪 HTTP {exc.code}: {raw[:200]}") from exc
        except Exception as exc:  # noqa: BLE001
            raise HaozhuError(f"豪猪网络异常: {type(exc).__name__}: {exc}") from exc
        try:
            data = json.loads(raw)
        except Exception as exc:  # noqa: BLE001
            raise HaozhuError(f"豪猪返回非 JSON: {raw[:200]}") from exc
        if not isinstance(data, dict):
            raise HaozhuError(f"豪猪返回结构异常: {raw[:200]}")
        return data

    @staticmethod
    def _ok(r: dict) -> bool:
        return str(r.get("code")) in ("0", "200")

    def login(self) -> str:
        if not self.user or not self.password:
            raise HaozhuError("缺少豪猪账号/密码（secrets/haozhuma.env 的 HZ_USER/HZ_PASS）")
        # pass 是 Python 关键字：登录接口的参数直接拼 URL，不走 _call 的统一 token 注入
        q = {"api": "login", "user": self.user, "pass": self.password}
        url = f"{self.base_url}/sms/?{urllib.parse.urlencode(q)}"
        req = urllib.request.Request(url, headers={"User-Agent": UA, "Accept": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                raw = resp.read(200_000).decode("utf-8", errors="replace")
        except Exception as exc:  # noqa: BLE001
            raise HaozhuError(f"豪猪登录失败: {exc}") from exc
        try:
            data = json.loads(raw)
        except Exception as exc:  # noqa: BLE001
            raise HaozhuError(f"豪猪登录返回非 JSON: {raw[:200]}") from exc
        if not self._ok(data) or not data.get("token"):
            raise HaozhuError(f"豪猪登录失败: {data.get('msg') or raw[:200]}")
        self.token = str(data["token"])
        return self.token

    def balance(self) -> str:
        r = self._call("getSummary")
        if not self._ok(r):
            raise HaozhuError(f"豪猪余额查询失败: {r.get('msg')}")
        return str(r.get("money") or "?")

    def pick_store(self, project_id: int, max_price: float = 0.0) -> list:
        return []

    def line_price(self, project_id: int, code_id: int) -> float | None:
        return None

    def take_phone(self, project_id: int, code_id: int = 0) -> str:
        # 豪猪偶尔回 "对接码[...]没有取到手机号,请重新尝试"（瞬时无号），重试几次即可
        last = None
        params: dict = {"sid": int(project_id)}
        if getattr(self, "uid_pin", ""):
            # 指定了对接码就不要再带 ascription：实测 uid + ascription=1 组合会回
            # 「没有取到手机号」（5JUQVJWOD6 的号是联通/移动实卡，被 ascription=1 过滤，
            # 2026-12-16 09:28 验证）；uid 自己就能限定号码来源。
            params["uid"] = self.uid_pin
        elif getattr(self, "ascription", 0):
            params["ascription"] = int(self.ascription)
        for attempt in range(1, 5):
            r = self._call("getPhone", **params)
            if self._ok(r) and str(r.get("phone") or "").strip():
                self.last_uid = str(r.get("uid") or "")
                # 69454 实测扣费不止一档：171 虚拟号 ¥3.30 / 134 实卡 ¥7.70（2026-12-15）。
                # 把对接码 uid、运营商、归属地打进日志，便于以后按价格分层挑号。
                self.last_meta = {
                    "uid": str(r.get("uid") or ""),
                    "sp": str(r.get("sp") or ""),
                    "gsd": str(r.get("phone_gsd") or ""),
                }
                log(f"  豪猪号码属性: 对接码={self.last_meta['uid'] or '?'} 运营商={self.last_meta['sp'] or '?'} 归属地={self.last_meta['gsd'] or '?'}")
                return str(r["phone"]).strip()
            last = r
            log(f"  豪猪取号第 {attempt} 次未出号: {str(r.get('msg') or '')[:60]}")
            time.sleep(2.5)
        raise HaozhuError(f"豪猪取号失败(sid={project_id}): {last.get('msg') if isinstance(last, dict) else last}")

    def poll_code(self, project_id: int, phone: str, timeout: float = 180.0, interval: float = 15.0) -> str:
        started = time.time()
        last_msg = ""
        while time.time() - started < timeout:
            r = self._call("getMessage", sid=int(project_id), phone=phone)
            yzm = str(r.get("yzm") or "").strip()
            sms = str(r.get("sms") or "").strip()
            msg = str(r.get("msg") or "").strip()
            if self._ok(r) and re.fullmatch(r"\d{4,8}", yzm):
                return yzm
            if self._ok(r) or sms:
                m = re.search(r"(?:验证码|校验码|码为|码是)[^\d]{0,6}(\d{4,8})", sms or msg)
                if m:
                    return m.group(1)
            if any(k in msg for k in ("释放", "不属于", "没有权限", "不存在", "失效")):
                raise HaozhuError(f"豪猪取码终止: {msg}")
            if msg != last_msg:
                log(f"  等待短信（{int(time.time() - started)}s）: {msg or '暂无消息'}")
                last_msg = msg
            time.sleep(interval)
        raise HaozhuError(f"取码超时（{int(timeout)}s）")

    def release(self, project_id: int, phone: str) -> bool:
        try:
            r = self._call("cancelRecv", sid=int(project_id), phone=phone)
            return self._ok(r)
        except Exception as exc:  # noqa: BLE001
            log(f"  释放号码失败: {exc}")
            return False

    def blacklist(self, project_id: int, phone: str) -> bool:
        try:
            r = self._call("addBlacklist", sid=int(project_id), phone=phone)
            return self._ok(r)
        except Exception as exc:  # noqa: BLE001
            log(f"  拉黑号码失败: {exc}")
            return False


# ---------------------------------------------------------------- 小浣熊 HTTP



def http_json(method: str, url: str, *, body: dict | None = None, headers: dict | None = None, timeout: float = 30.0) -> tuple[int, dict | str]:
    h = {"Accept": "application/json", "User-Agent": UA, "Origin": ORIGIN, "Referer": ORIGIN + "/"}
    if headers:
        h.update(headers)
    data = None
    if body is not None:
        data = json.dumps(body, separators=(",", ":")).encode()
        h.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, headers=h, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read(2_000_000).decode("utf-8", errors="replace")
            try:
                return resp.status, json.loads(raw)
            except Exception:  # noqa: BLE001
                return resp.status, raw
    except urllib.error.HTTPError as exc:
        raw = exc.read(200_000).decode("utf-8", errors="replace")
        try:
            return exc.code, json.loads(raw)
        except Exception:  # noqa: BLE001
            return exc.code, raw


def encrypt_credential(plain: str, key: bytes = CRED_KEY) -> str:
    """复刻网页登录页 encryptCredential：AES-128-CFB，随机 IV，输出 base64(iv‖密文)。"""
    from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes

    try:  # cryptography ≥ 43 把 CFB 标成弃用并挪到 decrepit，两条路径都兼容
        from cryptography.hazmat.decrepit.ciphers.modes import CFB
    except ImportError:  # pragma: no cover
        CFB = modes.CFB

    iv = os.urandom(16)
    encryptor = Cipher(algorithms.AES(key), CFB(iv)).encryptor()
    ct = encryptor.update(plain.encode("utf-8")) + encryptor.finalize()
    return base64.b64encode(iv + ct).decode()


def jwt_payload(token: str) -> dict:
    try:
        part = token.split(".")[1]
        part += "=" * (-len(part) % 4)
        return json.loads(base64.urlsafe_b64decode(part).decode("utf-8", errors="replace"))
    except Exception:  # noqa: BLE001
        return {}


def is_iam_token(token: str) -> bool:
    iss = jwt_payload(token).get("iss")
    return isinstance(iss, str) and iss.endswith("/iam")


def jwt_exp_ms(token: str) -> int:
    exp = jwt_payload(token).get("exp")
    return int(exp) * 1000 if isinstance(exp, (int, float)) and exp > 0 else 0


def load_hz_price_cache(path: str) -> dict:
    """豪猪每个 sid 的实测单价（元/条）。豪猪旧版 API 没有查价接口，只能按扣费实测积累。"""
    try:
        with open(path, encoding="utf-8") as fh:
            data = json.load(fh)
        return data if isinstance(data, dict) else {}
    except Exception:  # noqa: BLE001
        return {}


def save_hz_price_cache(path: str, cache: dict) -> None:
    try:
        os.makedirs(os.path.dirname(path), exist_ok=True)
        tmp = path + ".tmp"
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(cache, fh, ensure_ascii=False, indent=2, sort_keys=True)
        os.replace(tmp, path)
    except Exception as exc:  # noqa: BLE001
        log(f"写豪猪价格缓存失败（不影响注册）: {exc}")


def build_tiers(max_price: float, step: float = 0.5) -> list[tuple[float, float]]:
    """价格档位：0-0.5、0.5-1、1-1.5、1.5-2 …（首档含 0，其余左开右闭）。"""
    tiers: list[tuple[float, float]] = []
    lo = 0.0
    while lo < max_price - 1e-9:
        hi = min(lo + step, max_price)
        tiers.append((round(lo, 4), round(hi, 4)))
        lo = hi
    return tiers


def tiered_line_plan(jcsms: "Jcsms", project_id: int, max_price: float, per_tier: int = 1) -> list[dict]:
    """按档位从便宜到贵排出线路：每档取最便宜（有库存）的 up to per_tier 条。"""
    stores = jcsms.pick_store(project_id, max_price=max_price)
    stores.sort(key=lambda x: float(x.get("price") or 9e9))
    plan: list[dict] = []
    for lo, hi in build_tiers(max_price):
        picked = []
        for st in stores:
            price = float(st.get("price") or 9e9)
            if (price > lo or lo == 0.0) and price <= hi + 1e-9:
                picked.append(st)
                if len(picked) >= per_tier:
                    break
        for st in picked:
            plan.append({
                "tier": f"{lo:g}-{hi:g}",
                "tier_low": lo,
                "tier_high": hi,
                "code_id": int(st["code_id"]),
                "price": float(st["price"]),
                "available": int(st.get("available_number") or 0),
            })
    return plan


def gen_password() -> str:
    """生成满足上游规则的密码：8-32 位，含大小写字母、数字、特殊字符中的三项。"""
    import secrets
    import string

    alphabet = string.ascii_lowercase + string.ascii_uppercase + string.digits + "-_.!@#"
    while True:
        pw = "".join(secrets.choice(alphabet) for _ in range(20))
        classes = sum([any(c.islower() for c in pw), any(c.isupper() for c in pw),
                       any(c.isdigit() for c in pw), any(not c.isalnum() for c in pw)])
        if classes >= 3:
            return pw


def set_account_password(access: str, password: str) -> tuple[int, dict | str]:
    """PUT /api/web/auth/v1/set_password（body: {password: 密文}）。

    实测：成功后旧 access_token 立即失效（401），响应 data.access_token 是新的会话票，
    调用方必须换用新票并重新 confirm。
    """
    st, resp = http_json("PUT", ORIGIN + "/api/web/auth/v1/set_password",
                         body={"password": encrypt_credential(password)},
                         headers={"Authorization": "Bearer " + access})
    return st, resp


def nation_for_phone(nation: str, phone: str) -> str:
    """把 --nation auto 解析成实际区号：8 位号走 852（中国香港），11 位 1 开头走 86。

    疾驰 151688/70973 的线路号码类型是混的（同项目不同 code_id 会发 8 位港澳号或 11 位大陆号），
    实测 70973/1668895 发 8 位（523…），151688/1676853 发 11 位（162…）。
    """
    n = str(nation or "86").strip().lstrip("+") or "86"
    if n.lower() == "auto":
        return "852" if len(phone) == 8 else "86"
    return n


def dial_of(nation: str) -> str:
    """区号归一化：'86' / '+86' / '852' → '+86' / '+852'。"""
    n = str(nation or "86").strip().lstrip("+")
    return "+" + (n or "86")


def password_login(phone: str, password: str, nation: str = "86") -> tuple[str, dict | str]:
    """POST /api/iam/v1/auth/login/password/phone（不带 Authorization，phone/password 均密文）。

    实测正确密码 → 200 + data.access_token（IAM 票，仍需 iam/confirm）；
    错误密码 → 401 AUTH_ACCOUNT_OR_PASSWORD_INVALID。
    """
    st, resp = http_json("POST", IAM_BASE + "/auth/login/password/phone", body={
        "nation_code": str(nation or "86").strip().lstrip("+") or "86",
        "phone": encrypt_credential(phone),
        "password": encrypt_credential(password),
    })
    tok = ""
    if st == 200 and isinstance(resp, dict):
        tok = str((resp.get("data") or {}).get("access_token") or "").strip()
        if tok.lower().startswith("bearer "):
            tok = tok[7:].strip()
    return tok, resp


def device_name_of(uid: str) -> str:
    """与 xhx2api upstream.deviceNameOf 同算法：同一 uid 永远得到同一个机器名。"""
    digest = hashlib.sha256(("device-name|" + uid).encode()).digest()
    alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ0123456789"
    return "DESKTOP-" + "".join(alphabet[digest[i] % len(alphabet)] for i in range(7))


def file_name_for(uid: str) -> str:
    name = re.sub(r"[^A-Za-z0-9._-]", "_", uid.strip())
    while ".." in name:
        name = name.replace("..", "_")
    name = name.strip(".")
    if not name:
        name = "acct-" + hashlib.sha256(uid.encode()).hexdigest()[:12]
    if len(name) > 120:
        name = name[:100] + "-" + hashlib.sha256(uid.encode()).hexdigest()[:12]
    return name + ".json"


def backup_auths(auth_dir: str, ledger: str = "") -> str:
    """把 auths/ 与台账打包进 .workbuddy/backups/（攒号防丢，每次成功落盘后自动调用）。"""
    import tarfile

    backups_dir = os.path.join(REPO_ROOT, ".workbuddy/backups")
    os.makedirs(backups_dir, exist_ok=True)
    stamp = datetime.now().strftime("%Y%m%d-%H%M%S")
    dest = os.path.join(backups_dir, f"auths-{stamp}.tar.gz")
    tmp = dest + ".tmp"
    with tarfile.open(tmp, "w:gz") as tf:
        if os.path.isdir(auth_dir):
            for name in sorted(os.listdir(auth_dir)):
                if name.endswith(".json"):
                    tf.add(os.path.join(auth_dir, name), arcname=os.path.join("auths", name))
        if ledger and os.path.exists(ledger):
            tf.add(ledger, arcname="ledger.jsonl")
    os.replace(tmp, dest)
    os.chmod(dest, 0o600)
    return dest


def write_auth(auth_dir: str, data: dict) -> str:
    os.makedirs(auth_dir, mode=0o700, exist_ok=True)
    path = os.path.join(auth_dir, file_name_for(data["uid"]))
    tmp = f"{path}.tmp.{os.getpid()}.{uuid.uuid4().hex[:8]}"
    raw = json.dumps(data, indent=2, ensure_ascii=False).encode()
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    try:
        os.write(fd, raw)
        os.fsync(fd)
    finally:
        os.close(fd)
    os.replace(tmp, path)
    return path


# ---------------------------------------------------------------- 浏览器环节


def playwright_proxy(url: str) -> dict | None:
    """把 socks5h://user:pass@host:port / http://... 解析成 playwright 的 proxy 字典。"""
    url = (url or "").strip()
    if not url:
        return None
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme not in ("http", "https", "socks5", "socks5h", "socks4"):
        return None
    scheme = "socks5" if parsed.scheme in ("socks5", "socks5h") else parsed.scheme
    # Chromium/Playwright 只认 socks5://；socks5h 在 curl 里表示远端 DNS，Chromium 的 SOCKS5 本身就走远端解析
    server = f"{scheme}://{parsed.hostname}" + (f":{parsed.port}" if parsed.port else "")
    info: dict = {"server": server}
    if parsed.username:
        info["username"] = urllib.parse.unquote(parsed.username)
    if parsed.password:
        info["password"] = urllib.parse.unquote(parsed.password)
    return info


async def browser_send_sms(phone: str, profile_dir: str, headless: bool = False, invite_code: str = "", proxy: str = "", nation: str = "86") -> dict:
    """打开登录页 → 手机号登录 → 发码；返回 /api/iam/v1/sms/send 的响应。

    只依赖 patchright（真实 Chrome + 持久化 profile 才能过 traceless 风控）。
    proxy 非空时整个浏览器走该代理（换出口 IP，绕开同 IP 发码限流）。
    """
    from patchright.async_api import async_playwright

    os.makedirs(profile_dir, exist_ok=True)
    launch_kwargs: dict = dict(
        channel="chrome",
        headless=headless,
        locale="zh-CN",
        viewport={"width": 1280, "height": 900},
        args=["--disable-blink-features=AutomationControlled"],
    )
    px = playwright_proxy(proxy)
    if px:
        launch_kwargs["proxy"] = px
    async with async_playwright() as p:
        ctx = await p.chromium.launch_persistent_context(profile_dir, **launch_kwargs)
        try:
            import asyncio

            page = ctx.pages[0] if ctx.pages else await ctx.new_page()
            captured: dict = {}
            got = asyncio.Event()

            async def on_resp(r):
                if "/api/iam/v1/sms/send" not in r.url:
                    return
                try:
                    body = await r.text()
                except Exception as exc:  # noqa: BLE001
                    body = json.dumps({"raw": f"<read body failed: {exc}>"})
                captured["status"] = r.status
                captured["body"] = body
                got.set()

            page.on("response", lambda r: asyncio.ensure_future(on_resp(r)))

            # 点击「发送验证码」偶尔会静默不触发请求（页面验证码实例已失效/风控瞬时拒）：
            # 刷新页面重来，最多 3 次。拿到 HTTP 响应（哪怕是 429/400）就不再重试，由调用方判定。
            last_tail = ""
            for attempt in range(1, 4):
                captured.clear()
                got.clear()
                await page.goto(login_url_for(invite_code), wait_until="domcontentloaded", timeout=45000)
                # 等登录页 SSR 水合完成、阿里云 SDK 就绪（页面要初始化验证码，约 2~4s）
                await page.wait_for_timeout(4500)
                await page.locator("button", has_text="手机号登录").first.click()
                await page.wait_for_selector("#login-identifier", state="visible", timeout=10000)
                await page.wait_for_timeout(700)
                # 区号不是 +86 时要切国家/地区（radix select：点 .auth-nation 后选 role=option）
                if str(nation or "86").strip().lstrip("+") != "86":
                    dial = dial_of(nation)
                    await page.locator(".auth-nation").first.click()
                    await page.wait_for_timeout(500)
                    await page.locator("[role=option]", has_text=dial).first.click()
                    await page.wait_for_timeout(500)
                    shown = (await page.locator(".auth-nation").first.inner_text()).strip()
                    if dial not in shown:
                        raise RuntimeError(f"区号切换失败：期望 {dial}，页面显示 {shown!r}")
                    log(f"  已切换国家/地区 → {shown}")
                consent = page.locator("#login-consent")
                if (await consent.get_attribute("aria-checked")) != "true":
                    await consent.click()
                    await page.wait_for_timeout(250)
                await page.fill("#login-identifier", phone)
                await page.wait_for_timeout(500)
                send_btn = page.locator("button", has_text="发送验证码").filter(visible=True).first
                await send_btn.click()
                try:
                    await asyncio.wait_for(got.wait(), 22)
                    break
                except asyncio.TimeoutError:
                    last_tail = (await page.locator("body").inner_text()).replace("\n", " ")[-160:]
                    log(f"  第 {attempt} 次点击发送后 22 秒没发出 /api/iam/v1/sms/send，刷新重试")
                    if attempt >= 3:
                        raise RuntimeError(f"3 次点击发送都没发出 /api/iam/v1/sms/send；页面尾部文案: {last_tail}") from None
                    await page.wait_for_timeout(1500)
            body = captured.get("body") or ""
            try:
                parsed = json.loads(body)
            except Exception:  # noqa: BLE001
                parsed = {"raw": body[:300]}
            return {"status": captured.get("status"), "body": parsed}
        finally:
            await ctx.close()


# ---------------------------------------------------------------- 主流程


def do_register(args, jcsms: Jcsms, invite_code: str = "") -> dict:
    """一次完整注册，返回结果 dict（含 ok/uid/auth_file/error）。"""
    result: dict = {"ok": False, "ts": now_rfc3339(), "invite_code_used": invite_code}
    if getattr(args, "tier", ""):
        result["tier"] = args.tier
        result["tier_price"] = getattr(args, "tier_price", 0)
    project_id = int(args.project_id)
    code_id = int(args.code_id or 0)
    phone = (args.phone or "").strip()
    taken = False
    released = False
    is_hz = getattr(args, "provider", "jcsms") == "haozhuma"
    bal_start = None
    try:
        bal_start = float(jcsms.balance())
    except Exception:  # noqa: BLE001
        pass

    try:
        if not phone:
            if is_hz:
                # 豪猪：sid 即项目 ID；没有线路/价格查询接口，单线路直取
                phone = jcsms.take_phone(project_id, code_id)
            elif args.engine == "official":
                phone = jcsms.take_phone_official(project_id)
            elif not code_id:
                stores = jcsms.pick_store(project_id, max_price=args.max_price)
                log(f"项目 {project_id} 可用线路 {len(stores)} 条（上限 ¥{args.max_price}），最便宜 code_id={stores[0]['code_id']} ¥{stores[0]['price']}")
                last_err = None
                for st in stores[:6]:
                    try:
                        phone = jcsms.take_phone(project_id, int(st["code_id"]))
                        code_id = int(st["code_id"])
                        break
                    except JcsmsError as exc:  # 线路占满/下线 → 顺延下一条
                        last_err = exc
                        log(f"  线路 {st['code_id']} 取号失败: {exc}")
                if not phone:
                    raise JcsmsError(f"前 6 条线路都取号失败: {last_err}")
            else:
                price = jcsms.line_price(project_id, code_id)
                if args.max_price and args.max_price > 0 and price is not None and price > args.max_price:
                    raise JcsmsError(f"线路 {code_id} 单价 ¥{price:.2f} 超过上限 ¥{args.max_price:.2f}，已中止（未取号）")
                if price is not None:
                    log(f"线路 {code_id} 单价 ¥{price:.2f}（上限 ¥{args.max_price}）")
                phone = jcsms.take_phone(project_id, code_id)
            taken = True
        result.update(phone_mask=mask(phone), project_id=project_id, code_id=code_id, provider="haozhuma" if is_hz else "jcsms")
        if is_hz:
            result["hz_uid"] = str(getattr(jcsms, "last_uid", "") or "")
        provider_label = "豪猪" if is_hz else "疾驰"
        log(f"已取号 {mask(phone)}（{provider_label} 项目 {project_id}{' / 线路 ' + str(code_id) if not is_hz else ''}），余额 ¥{jcsms.balance()}")

        # 2. 浏览器发码（阿里云 traceless 验证在此完成）
        nation_eff = nation_for_phone(getattr(args, "nation", "86"), phone)
        sms = asyncio_run(browser_send_sms(phone, args.profile_dir, headless=args.headless, invite_code=invite_code, proxy=getattr(args, "proxy", ""), nation=nation_eff))
        status, body = sms["status"], sms["body"]
        log(f"发送验证码响应 HTTP {status}: {json.dumps(body, ensure_ascii=False)[:220]}")
        if status != 200 or not isinstance(body, dict) or body.get("code") != "OK":
            raise RuntimeError(f"发码失败: HTTP {status} {json.dumps(body, ensure_ascii=False)[:200]}")
        data = body.get("data") or {}
        verification_id = str(data.get("verification_id") or "")
        if not verification_id:
            raise RuntimeError(f"发码响应缺少 verification_id: {body}")
        log(f"verification_id={verification_id} 有效期 {data.get('expires_in')}s")

        # 3. 取码
        code = jcsms.poll_code(project_id, phone, timeout=args.code_timeout)
        log(f"收到验证码（{len(code)} 位），开始登录")

        # 4. IAM 短信登录
        payload = {
            "nation_code": dial_of(nation_eff),
            "phone": encrypt_credential(phone),
            "verification_id": verification_id,
            "verification_code": code,
        }
        st, resp = http_json("POST", f"{IAM_BASE}/auth/login/sms", body=payload)
        if st != 200 or not isinstance(resp, dict) or resp.get("code") != "OK":
            raise RuntimeError(f"短信登录失败: HTTP {st} {json.dumps(resp, ensure_ascii=False)[:240]}")
        d = resp.get("data") or {}
        access = str(d.get("access_token") or "").strip()
        if access.lower().startswith("bearer "):
            access = access[7:].strip()
        if not access:
            raise RuntimeError(f"登录响应没有 access_token: keys={list(d.keys())}")
        refresh = str(d.get("refresh_token") or "").strip()
        log(f"登录成功：IAM票={is_iam_token(access)} token_len={len(access)} 响应字段={sorted(d.keys())}")

        # 5. IAM confirm（幂等）
        if is_iam_token(access):
            cbody = confirm_body_for(invite_code)
            st, cresp = http_json("POST", f"{AUTH_BASE}/iam/confirm", body=cbody, headers={"Authorization": "Bearer " + access})
            if st != 200 or (isinstance(cresp, dict) and str(cresp.get("code")) not in ("0", "OK")):
                raise RuntimeError(f"iam/confirm 失败: HTTP {st} {json.dumps(cresp, ensure_ascii=False)[:200]}")
            log("iam/confirm OK" + ("（携带邀请归因）" if invite_code else ""))

        # 6. user_info
        auth_hdr = {"Authorization": "Bearer " + access}
        st, uresp = http_json("GET", f"{AUTH_BASE}/user_info", headers=auth_hdr)
        if st != 200 or not isinstance(uresp, dict):
            raise RuntimeError(f"user_info 失败: HTTP {st} {str(uresp)[:200]}")
        udata = uresp.get("data") if isinstance(uresp.get("data"), dict) else uresp
        uid = str(udata.get("id") or "").strip()
        if not uid:
            raise RuntimeError(f"user_info 没有 id: {str(uresp)[:240]}")
        nickname = str(udata.get("name") or udata.get("nickname") or "").strip() or uid
        created_at = str(udata.get("created_at") or "").strip()
        trusted = udata.get("trusted_device") if isinstance(udata.get("trusted_device"), dict) else {}
        bound = bool(trusted.get("bound"))
        log(f"user_info: uid={uid} nickname={nickname!r} created_at={created_at!r} password_set={udata.get('password_status')} bound={bound}")

        # 6.5 设置登录密码（password_status=unset 时）：之后可用 login/password/phone 二次登录续期
        #     实测 set_password 会让旧 token 立刻失效并返回新 token，必须换用新票 + 重新 confirm。
        account_password = ""
        if str(udata.get("password_status") or "") != "set":
            cand = gen_password()
            st, sp = set_account_password(access, cand)
            if st == 200 and isinstance(sp, dict) and str(sp.get("code")) in ("0", "OK"):
                newtok = str((sp.get("data") or {}).get("access_token") or "").strip()
                if newtok.lower().startswith("bearer "):
                    newtok = newtok[7:].strip()
                if newtok:
                    access = newtok
                    if is_iam_token(access):
                        http_json("POST", f"{AUTH_BASE}/iam/confirm", body={}, headers={"Authorization": "Bearer " + access})
                st2, u2 = http_json("GET", f"{AUTH_BASE}/user_info", headers={"Authorization": "Bearer " + access})
                u2d = u2.get("data") if isinstance(u2, dict) and isinstance(u2.get("data"), dict) else {}
                if str(u2d.get("password_status") or "") == "set":
                    account_password = cand
                    log("已设置登录密码（可密码二次登录）")
                else:
                    log(f"set_password 后 password_status 仍为 {u2d.get('password_status')!r}，未保存密码")
            else:
                log(f"设置密码失败（不影响入池）: HTTP {st} {json.dumps(sp, ensure_ascii=False)[:160] if isinstance(sp, dict) else str(sp)[:160]}")
        else:
            log("账号已带密码（旧号），无法设置新密码；仅保存手机号供短信登录")

        # 7. 绑可信设备
        client_device_id = str(uuid.uuid4())
        bound_at = ""
        if not bound:
            bind_body = {
                "client_device_id_source": "unknown",
                "client_device_id": client_device_id,
                "client_platform": "desktop-windows",
                "client_version": CLIENT_VERSION,
                "device_name": device_name_of(uid),
                "os": "windows",
                "os_version": "10.0.19045",
                "application": "desktop",
                "push_permission": "unknown",
            }
            bind_headers = {
                "Authorization": "Bearer " + access,
                "X-Client-Name": "@raccoon/office-desktop",
                "X-Client-Platform": "desktop-windows",
                "X-Client-Version": CLIENT_VERSION,
                "X-Client-Channel": "official",
                "X-Client-Device-ID": client_device_id,
                "X-Request-Id": str(uuid.uuid4()),
            }
            st, bresp = http_json("POST", f"{AUTH_BASE}/devices_current_bind", body=bind_body, headers=bind_headers)
            ok_bind = st == 200 and isinstance(bresp, dict) and str(bresp.get("code")) in ("0", "OK")
            if ok_bind:
                bdata = bresp.get("data") or {}
                log(f"绑设备成功: device_id={str(bdata.get('device_id'))[:12]}… trusted={bdata.get('trusted_device')}")
                bound, bound_at = True, now_rfc3339()
            elif isinstance(bresp, dict) and str(bresp.get("code")) == "100002" and any(
                k in json.dumps(bresp, ensure_ascii=False).lower() for k in ("bound", "exist", "mismatch", "already")
            ):
                log("绑设备: 上游表示该会话已有设备（按已绑处理）")
                bound, bound_at = True, now_rfc3339()
            else:
                log(f"绑设备失败（账号仍可用，只是没有每日积分）: HTTP {st} {json.dumps(bresp, ensure_ascii=False)[:200] if isinstance(bresp, dict) else str(bresp)[:200]}")
        else:
            log("账号已是 bound 状态，跳过绑设备")

        # 7.5 领桌面端/移动端一次性登录奖励（各 3000，幂等；和 xhx2api 入池 claimWelcome 同一套接口）
        # 实测首次调用可能瞬时 500（2026-12-15 8498813：桌面端 grant 首次 HTTP 500，重试即 granted=true），故重试 3 次。
        def grant_once(label: str, path: str, hdrs: dict) -> bool:
            for attempt in range(1, 4):
                st, gresp = http_json("POST", ORIGIN + path, body={}, headers=hdrs)
                if st == 200 and isinstance(gresp, dict) and str(gresp.get("code")) in ("0", "OK"):
                    got = bool(((gresp.get("data") or {}).get("granted")))
                    log(f"{label}登录奖励: granted={got} (HTTP {st}，第 {attempt} 次)")
                    return got
                log(f"{label}登录奖励 HTTP {st}（第 {attempt} 次），重试...")
                time.sleep(2.0)
            return False

        dgrant = grant_once("桌面端", "/api/web/desktop/v1/login/points/grant", desktop_headers(access))
        mgrant = grant_once("移动端", "/api/web/mobile/v1/login/points/grant", mobile_headers(access))

        # 8. 积分快照 + 任务状态 + 邀请信息（和上游 /points/v1/tasks、/points/v1/balance 同口径）
        credit, credit_at = 0, ""
        pdata: dict = {}
        st, presp = http_json("GET", ORIGIN + "/api/web/points/v1/balance", headers=desktop_headers(access))
        if st == 200 and isinstance(presp, dict) and presp.get("code") == 0:
            pdata = presp.get("data") or {}
            credit = int(pdata.get("available_points") or 0)
            credit_at = now_rfc3339()
            log(f"积分快照: available_points={credit}")
        else:
            log(f"积分快照查询失败（不影响入池）: HTTP {st}")

        task_states: list = []
        invitee_task_states: list = []
        invite_info: dict = {}
        st, tresp = http_json("GET", ORIGIN + "/api/web/points/v1/tasks", headers=desktop_headers(access))
        if st == 200 and isinstance(tresp, dict) and tresp.get("code") == 0:
            tdata = tresp.get("data") or {}
            task_states = tdata.get("new_user_task_states") or []
            invitee_task_states = tdata.get("invitee_task_states") or []
            invite_info = tdata.get("invite") or {}
        tasks_map = {str(t.get("key")): str(t.get("status")) for t in task_states if isinstance(t, dict)}
        tasks_done = sum(1 for v in tasks_map.values() if v == "completed")
        tasks_total = len(tasks_map)
        signed_today = False
        # 日签到：看今天的积分流里有没有 daily_grant（东八区自然日）
        try:
            from datetime import timedelta

            day_cst = datetime.now(timezone(timedelta(hours=8))).strftime("%Y-%m-%d")
            st, bresp = http_json("GET", ORIGIN + "/api/web/points/v1/bills?type=income", headers=desktop_headers(access))
            if st == 200 and isinstance(bresp, dict) and bresp.get("code") == 0:
                for it in ((bresp.get("data") or {}).get("items") or []):
                    gt = str(it.get("grant_at") or it.get("created_at") or "")
                    if it.get("biz_type") == "daily_grant" and gt[:10] == day_cst:
                        signed_today = True
                        break
        except Exception:  # noqa: BLE001
            pass

        report = {
            "phone": dial_of(nation_eff) + phone,
            "authorization": {"access_token": access},
            "points": {
                "available_points": credit,
                "available": credit,
                "tasks": tasks_map,
                "tasks_done": tasks_done,
                "tasks_total": tasks_total,
                "checked_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%f+00:00"),
                "daily": int(pdata.get("daily_points") or 0),
                "signed_today": signed_today,
                "monthly": int(pdata.get("monthly_points") or 0),
                "reward": int(pdata.get("reward_points") or 0),
                "topup": int(pdata.get("topup_points") or 0),
            },
            "invite": {
                "invite_code": invite_info.get("invite_code", ""),
                "invited_by": invite_code,
                "registered_invitee_count": invite_info.get("registered_invitee_count", 0),
                "granted_points": invite_info.get("granted_points", 0),
                "remaining_reward_invitees": invite_info.get("remaining_reward_invitees", 0),
            },
            "invitee_tasks": {str(t.get("key")): str(t.get("status")) for t in invitee_task_states if isinstance(t, dict)},
            "uid": uid,
            "nickname": nickname,
            "created_at": created_at,
            "device_bound": bool(bound),
            "grants": {"desktop_granted": dgrant, "mobile_granted": mgrant},
        }
        log(f"任务状态: {tasks_map} done={tasks_done}/{tasks_total} invite_code={invite_info.get('invite_code','')} "
            f"invited_by={invite_code} invitee_tasks={report['invitee_tasks']}")

        # 9. 写 auths/<uid>.json
        auth = {
            "uid": uid,
            "nickname": nickname,
            "access_token": access,
        }
        if phone:
            auth["phone"] = phone
        if nation_eff != "86":
            auth["nation"] = nation_eff
        if account_password:
            auth["password"] = account_password
            auth["password_set_at"] = now_rfc3339()
        if credit_at:
            auth["credit"] = credit
            auth["credit_at"] = credit_at
        if refresh:
            auth["refresh_token"] = refresh
        exp = jwt_exp_ms(access)
        if exp:
            auth["expires_at"] = exp
        if created_at:
            auth["register_at"] = created_at
        auth["imported_at"] = now_rfc3339()
        auth["device_bound"] = "bound" if bound else "unbound"
        auth["device_checked_at"] = now_rfc3339()
        if client_device_id and bound:
            auth["client_device_id"] = client_device_id
        if bound_at:
            auth["device_bound_at"] = bound_at
        path = write_auth(args.auth_dir, auth)
        log(f"已写入 {path}（uid={uid} expires_at={auth.get('expires_at', 0)}）")
        try:
            bk = backup_auths(args.auth_dir, getattr(args, "ledger", ""))
            log(f"已备份 auths → {bk}")
        except Exception as exc:  # noqa: BLE001
            log(f"备份 auths 失败（账号文件本身已落盘）: {exc}")
        report_dir = getattr(args, "report_dir", "") or os.path.join(os.path.dirname(args.ledger), "accounts")
        os.makedirs(report_dir, exist_ok=True)
        report_path = os.path.join(report_dir, file_name_for(uid))
        with open(report_path, "w", encoding="utf-8") as fh:
            json.dump(report, fh, ensure_ascii=False, indent=2)
        log(f"已写入账号报告 {report_path}")
        result.update(
            ok=True, uid=uid, nickname=nickname, auth_file=path, bound=bound,
            password_saved=bool(account_password),
            invite_code=str(invite_info.get("invite_code") or ""),
            invitee_tasks=report["invitee_tasks"],
            points_available=credit, tasks_done=tasks_done, tasks_total=tasks_total,
            grants=report["grants"], report_file=report_path,
        )

    except Exception as exc:  # noqa: BLE001
        log(f"失败: {exc}")
        result["error"] = str(exc)
    finally:
        if taken and not args.keep_phone and not released:
            # 豪猪必须先 addBlacklist 再 cancelRecv：先释放后拉黑会得到「拉黑失败,没有任务」
            # （2026-12-15 实测；之前拉黑分支写在 release 之后，从未生效，同一个死号被反复分配）。
            if is_hz and getattr(args, "hz_blacklist", False) and not result.get("ok") and "取码超时" in str(result.get("error") or ""):
                if jcsms.blacklist(project_id, phone):
                    log(f"已拉黑号码 {mask(phone)}（豪猪：{int(args.code_timeout)} 秒没码）")
                else:
                    log(f"拉黑号码 {mask(phone)} 失败（继续正常释放）")
            released = jcsms.release(project_id, phone)
            log(f"释放号码 {mask(phone)}: {'OK' if released else '失败'}")
        result["released"] = released
        if bal_start is not None:
            try:
                spent = round(bal_start - float(jcsms.balance()), 3)
            except Exception:  # noqa: BLE001
                spent = 0.0
            if spent > 0:
                result["spent"] = spent
            if is_hz and result.get("ok") and spent > 0:
                cache_path = getattr(args, "hz_price_cache", "")
                if cache_path:
                    cache = load_hz_price_cache(cache_path)
                    hz_uid = str(result.get("hz_uid") or "")
                    key = f"uid:{hz_uid}" if hz_uid else f"sid:{project_id}"
                    prev = cache.get(key)
                    cache[key] = spent
                    save_hz_price_cache(cache_path, cache)
                    log(f"豪猪实测单价 ¥{spent:.2f}（{key}，已记入 {cache_path}"
                        + (f"，上次 ¥{float(prev):.2f}" if prev not in (None, spent) else "") + "）")
    return result


def relogin(uid: str, auth_dir: str, proxy: str = "") -> dict:
    """用 auths/<uid>.json 里存的手机号+密码重新登录（IAM 票 30 天到期后的续期路径）。

    链路：login/password/phone → iam/confirm → user_info → （未绑则）devices_current_bind
    → 原子回写 access_token / expires_at。密码只存在于 auths 文件里。
    """
    path = os.path.join(auth_dir, file_name_for(uid))
    if not os.path.exists(path):
        return {"ok": False, "uid": uid, "error": f"找不到 {path}"}
    with open(path, encoding="utf-8") as fh:
        data = json.load(fh)
    phone = str(data.get("phone") or "").strip()
    password = str(data.get("password") or "").strip()
    if not phone or not password:
        return {"ok": False, "uid": uid, "error": "该账号文件里没有保存手机号/密码，无法密码登录"}
    tok, resp = password_login(phone, password, nation=str(data.get("nation") or "86"))
    if not tok:
        return {"ok": False, "uid": uid, "error": f"密码登录失败: {json.dumps(resp, ensure_ascii=False)[:200] if isinstance(resp, dict) else str(resp)[:200]}"}
    if is_iam_token(tok):
        http_json("POST", AUTH_BASE + "/iam/confirm", body={}, headers={"Authorization": "Bearer " + tok})
    st, u = http_json("GET", AUTH_BASE + "/user_info", headers={"Authorization": "Bearer " + tok})
    if st != 200 or not isinstance(u, dict):
        return {"ok": False, "uid": uid, "error": f"user_info 失败: HTTP {st}"}
    ud = u.get("data") if isinstance(u.get("data"), dict) else u
    if str(ud.get("id") or "") != uid:
        return {"ok": False, "uid": uid, "error": f"登录到的是另一个账号 {ud.get('id')}"}
    bound = bool((ud.get("trusted_device") or {}).get("bound"))
    client_device_id = str(data.get("client_device_id") or uuid.uuid4())
    if not bound:
        bbody = {
            "client_device_id_source": "unknown", "client_device_id": client_device_id,
            "client_platform": "desktop-windows", "client_version": CLIENT_VERSION,
            "device_name": device_name_of(uid), "os": "windows", "os_version": "10.0.19045",
            "application": "desktop", "push_permission": "unknown",
        }
        bh = {
            "Authorization": "Bearer " + tok, "X-Client-Name": "@raccoon/office-desktop",
            "X-Client-Platform": "desktop-windows", "X-Client-Version": CLIENT_VERSION,
            "X-Client-Channel": "official", "X-Client-Device-ID": client_device_id,
            "X-Request-Id": str(uuid.uuid4()),
        }
        stb, b = http_json("POST", AUTH_BASE + "/devices_current_bind", body=bbody, headers=bh)
        if stb == 200 and isinstance(b, dict) and str(b.get("code")) in ("0", "OK"):
            bound = True
        elif isinstance(b, dict) and str(b.get("code")) == "100002":
            bound = True
    data["access_token"] = tok
    exp = jwt_exp_ms(tok)
    if exp:
        data["expires_at"] = exp
    data["device_bound"] = "bound" if bound else "unbound"
    data["device_checked_at"] = now_rfc3339()
    if bound and client_device_id:
        data["client_device_id"] = client_device_id
    write_auth(auth_dir, data)
    log(f"密码二次登录成功: uid={uid} expires_at={data.get('expires_at', 0)} bound={bound}")
    return {"ok": True, "uid": uid, "bound": bound, "expires_at": data.get("expires_at", 0)}


def asyncio_run(coro):
    import asyncio

    return asyncio.run(coro)


def load_env_file(path: str) -> None:
    if not path or not os.path.exists(path):
        return
    for line in open(path, encoding="utf-8"):
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        k, v = line.split("=", 1)
        k, v = k.strip(), v.strip().strip('"').strip("'")
        if k and k not in os.environ:
            os.environ[k] = v


def main() -> int:
    ap = argparse.ArgumentParser(description="小浣熊手机号注册（疾驰接码 + patchright 过验证码 + 协议登录）")
    ap.add_argument("--project-id", type=int, default=151688, help="疾驰项目 ID（默认 151688 办公小浣熊）")
    ap.add_argument("--engine", choices=["card", "official"], default="card", help="疾驰取号引擎：card 卡商引擎(getCardEnginePhone) / official 官方引擎(getPhone)")
    ap.add_argument("--code-id", type=int, default=0, help="疾驰线路 code_id；0 = 自动挑有库存的最便宜线路")
    ap.add_argument("--phone", default="", help="调试用：指定手机号（不走疾驰取号）")
    ap.add_argument("--env-file", default=os.path.join(REPO_ROOT, ".workbuddy/secrets/jcsms.env"), help="存放 JCSMS_TOKEN 的 env 文件")
    ap.add_argument("--auth-dir", default=os.path.join(REPO_ROOT, "auths"), help="xhx2api 的 auths 目录")
    ap.add_argument("--profile-dir", default=os.path.join(REPO_ROOT, ".workbuddy/xhx-register/chrome-profile"), help="持久化 Chrome profile 目录")
    ap.add_argument("--ledger", default=os.path.join(REPO_ROOT, ".workbuddy/reports/xhx-register/ledger.jsonl"))
    ap.add_argument("--count", type=int, default=1, help="连续注册账号数")
    ap.add_argument("--code-timeout", type=float, default=200.0, help="等短信超时（秒）；上游 verification_id 有效期 300s")
    ap.add_argument("--headless", action="store_true", help="不要用（无头必被风控拒），仅调试留档")
    ap.add_argument("--keep-phone", action="store_true", help="不释放号码（调试用）")
    ap.add_argument("--invite-code", default="", help="用指定邀请码注册（走邀请链接归因，新号多一笔受邀奖励，邀请人得 3000+）")
    ap.add_argument("--nation", default="86", help="手机号区号：86 中国大陆（默认）/ 852 中国香港 / 853 中国澳门 / 81 日本（疾驰 151688、70973 线路发的是 8 位港澳号，必须用 852）")
    ap.add_argument("--chain", action="store_true", help="链式邀请：第 1 个号用 --invite-code，之后每个号用上一个新号自己的 invite_code")
    ap.add_argument("--report-dir", default=os.path.join(REPO_ROOT, ".workbuddy/reports/xhx-register/accounts"), help="账号报告（对齐 phone/authorization/points 结构）目录")
    ap.add_argument("--max-price", type=float, default=2.0, help="单条线路单价上限（元）；0 = 不限。超过上限的线路直接拒绝，不取号")
    ap.add_argument("--tiers", default="0.5,1,1.5,2", help="价格档位边界（元，逗号分隔）：默认 0-0.5 → 0.5-1 → 1-1.5 → 1.5-2，便宜的档位先试")
    ap.add_argument("--lines-per-tier", type=int, default=1, help="每个档位最多试几条线路（按价格从低到高）")
    ap.add_argument("--tier-wait", type=float, default=65.0, help="升档/换线前等待秒数（上游发码 retry_after=60）")
    ap.add_argument("--plan", action="store_true", help="只打印按档位排出的线路计划，不取号不注册")
    ap.add_argument("--proxy", default=None, help="浏览器出站代理（不传 = 取 secrets/proxy.env 的 PROXY_SOCKS_DOMAIN；传 none 或空串 = 直连；也可传 http://user:pass@host:port）")
    ap.add_argument("--proxy-file", default=os.path.join(REPO_ROOT, ".workbuddy/secrets/proxy.env"), help="代理凭据 env 文件")
    ap.add_argument("--relogin", default="", help="用已保存的手机号+密码重新登录指定 uid（如 --relogin 8267841），不取号不注册")
    ap.add_argument("--provider", choices=["jcsms", "haozhuma"], default="jcsms", help="接码平台：jcsms 疾驰（默认）/ haozhuma 豪猪")
    ap.add_argument("--hz-env-file", default=os.path.join(REPO_ROOT, ".workbuddy/secrets/haozhuma.env"), help="豪猪凭据 env 文件（HZ_USER/HZ_PASS/HZ_SID/HZ_BASE）")
    ap.add_argument("--hz-sid", type=int, default=0, help="豪猪项目 ID（sid）；不传取 HZ_SID")
    ap.add_argument("--hz-base", default="", help="豪猪服务器地址（默认 HZ_BASE 或 https://api.haozhuma.com）")
    ap.add_argument("--hz-blacklist", action="store_true", help="豪猪取码超时后拉黑该号码（文档建议，默认不拉黑只释放）")
    ap.add_argument("--providers", default="", help="多平台组合模式（逗号分隔，如 jcsms,haozhuma）：疾驰各档位线路 + 豪猪 sid 拼成一条升档阶梯")
    ap.add_argument("--projects", default="", help="组合模式：疾驰项目 ID 列表（逗号分隔），默认用 --project-id")
    ap.add_argument("--hz-sids", default="", help="组合模式：豪猪 sid 列表（逗号分隔），默认用 --hz-sid / HZ_SID")
    ap.add_argument("--hz-price", type=float, default=0.0, help="豪猪单价（元/条）；0 = 用实测缓存（按 sid 或 uid 分开记）")
    ap.add_argument("--hz-ascription", type=int, default=1, choices=[0, 1, 2], help="豪猪号码类型：1=只取虚拟号（便宜档，默认）/ 2=只取实卡（贵）/ 0=不限")
    ap.add_argument("--hz-uid", default="", help="豪猪对接码（固定某条 uid，如 69454-M1BPPOY3TH）；空=按 --hz-ascription 自动")
    ap.add_argument("--hz-max-price", type=float, default=3.5, help="豪猪单价上限（元）：已知单价超过则不排入（69454 实测 ¥3.30，超出 0-2 档，只能当兜底）")
    ap.add_argument("--hz-price-cache", default=os.path.join(REPO_ROOT, ".workbuddy/reports/xhx-register/haozhuma_prices.json"), help="豪猪实测单价缓存文件（do_register 成功后按余额差写入）")
    ap.add_argument("--ratelimit-wait", type=float, default=900.0, help="发码遇 429 限流时原地等待秒数，再重试同一线路（最多 2 次重试）")
    ap.add_argument("--keep-going", action="store_true", help="--count 批量时单个账号失败不中止，继续下一个（默认失败即停）")
    args = ap.parse_args()

    load_env_file(args.env_file)
    load_env_file(args.proxy_file)
    load_env_file(args.hz_env_file)
    if args.proxy is None:
        args.proxy = os.environ.get("PROXY_SOCKS_DOMAIN", "")
    if str(args.proxy).strip().lower() in ("none", "direct", "-"):
        args.proxy = ""
    if args.relogin:
        res = relogin(args.relogin, args.auth_dir)
        print(json.dumps(res, ensure_ascii=False))
        return 0 if res.get("ok") else 1
    # 价格档位边界：默认 0-0.5 → 0.5-1 → 1-1.5 → 1.5-2，便宜的先试
    boundaries = sorted(float(x) for x in args.tiers.split(",") if x.strip())
    if args.max_price and args.max_price > 0:
        boundaries = [x for x in boundaries if x <= args.max_price + 1e-9]
        if not boundaries or boundaries[-1] < args.max_price - 1e-9:
            boundaries.append(args.max_price)

    combined = [x.strip().lower() for x in (args.providers or "").split(",") if x.strip()]
    hz_client = None
    jcsms = None
    plan: list = []

    if combined:
        # ---- 多平台组合：疾驰各档位线路 + 豪猪 sid，拼成一条升档阶梯 ----
        if "jcsms" in combined:
            jcsms = Jcsms(os.environ.get("JCSMS_TOKEN", ""))
            try:
                log(f"疾驰余额 ¥{jcsms.balance()}")
            except Exception as exc:  # noqa: BLE001
                log(f"疾驰凭据校验失败: {exc}")
                return 2
            pids = [int(x) for x in (args.projects or str(args.project_id)).split(",") if x.strip()]
            all_stores: list = []
            for pid in pids:
                try:
                    stores = jcsms.pick_store(pid, max_price=boundaries[-1] if boundaries else 2.0)
                except Exception as exc:  # noqa: BLE001
                    log(f"疾驰项目 {pid} 线路查询失败: {exc}")
                    continue
                for st in stores:
                    st = dict(st)
                    st["project_id"] = pid
                    all_stores.append(st)
            all_stores.sort(key=lambda x: float(x.get("price") or 9e9))
            used: set = set()
            lo = 0.0
            for hi in boundaries:
                picked = []
                for st in all_stores:
                    price = float(st.get("price") or 9e9)
                    key = (int(st["project_id"]), int(st["code_id"]))
                    if (price > lo or lo == 0.0) and price <= hi + 1e-9 and key not in used:
                        picked.append(st)
                        used.add(key)
                        if len(picked) >= max(1, args.lines_per_tier):
                            break
                for st in picked:
                    plan.append({"provider": "jcsms", "tier": f"{lo:g}-{hi:g}",
                                 "code_id": int(st["code_id"]), "project_id": int(st["project_id"]),
                                 "price": float(st["price"]), "available": int(st.get("available_number") or 0)})
                lo = hi
        if "haozhuma" in combined:
            sids = [int(x) for x in (args.hz_sids or str(args.hz_sid) or os.environ.get("HZ_SID") or "").replace(" ", ",").split(",") if x.strip()]
            if not sids:
                log("缺少豪猪项目 ID：用 --hz-sids 69454 或 --hz-sid 69454")
                return 2
            hz_client = Haozhu(
                os.environ.get("HZ_USER", ""), os.environ.get("HZ_PASS", ""),
                base_url=(args.hz_base or os.environ.get("HZ_BASE") or "https://api.haozhuma.com"),
            )
            hz_client.ascription = int(args.hz_ascription or 0)
            hz_client.uid_pin = str(args.hz_uid or "").strip()
            try:
                log(f"豪猪余额 ¥{hz_client.balance()}（sid={','.join(str(x) for x in sids)}，号码类型={ {0:'不限',1:'虚拟号',2:'实卡'}[int(args.hz_ascription or 0)] }{'，对接码=' + hz_client.uid_pin if hz_client.uid_pin else ''}）")
            except Exception as exc:  # noqa: BLE001
                log(f"豪猪凭据校验失败: {exc}")
                return 2
            cache = load_hz_price_cache(args.hz_price_cache)
            uid_pin = str(args.hz_uid or "").strip()
            for sid in sids:
                key = f"uid:{uid_pin}" if uid_pin else f"sid:{sid}"
                price = float(args.hz_price) if args.hz_price else float(cache.get(key) or 0.0)
                if price and args.hz_max_price and price > args.hz_max_price + 1e-9:
                    log(f"豪猪 sid={sid}（{key}）已知单价 ¥{price:.2f} 超过上限 ¥{args.hz_max_price:.2f}，跳过")
                    continue
                plan.append({"provider": "haozhuma", "tier": "haozhuma",
                             "code_id": 0, "project_id": int(sid), "price": price, "available": 0})
                if price:
                    log(f"豪猪 sid={sid}（{key}）已知单价 ¥{price:.2f}")
                else:
                    log(f"豪猪 sid={sid}（{key}）单价未知（尚未实测）")
    else:
        if args.provider == "haozhuma":
            sid = int(args.hz_sid or os.environ.get("HZ_SID") or 0)
            if not sid:
                log("缺少豪猪项目 ID：请在豪猪客户端/网页查「小浣熊/商汤」的项目 ID，用 --hz-sid <数字> 传入，或写进 secrets/haozhuma.env 的 HZ_SID=...")
                return 2
            args.project_id = sid
            jcsms = Haozhu(
                os.environ.get("HZ_USER", ""), os.environ.get("HZ_PASS", ""),
                base_url=(args.hz_base or os.environ.get("HZ_BASE") or "https://api.haozhuma.com"),
            )
            jcsms.ascription = int(args.hz_ascription or 0)
            jcsms.uid_pin = str(args.hz_uid or "").strip()
        else:
            jcsms = Jcsms(os.environ.get("JCSMS_TOKEN", ""))
        try:
            bal = jcsms.balance()
        except Exception as exc:  # noqa: BLE001
            log(f"{'豪猪' if args.provider == 'haozhuma' else '疾驰'} 凭据校验失败: {exc}")
            return 2
        log(f"{'豪猪' if args.provider == 'haozhuma' else '疾驰'}余额 ¥{bal}，项目 {args.project_id}，目标 {args.count} 个账号")
        if args.provider == "haozhuma":
            plan = [{"provider": "haozhuma", "tier": "haozhuma", "tier_low": 0, "tier_high": 0, "code_id": 0,
                     "project_id": args.project_id, "price": 0.0, "available": 0}]
        elif args.code_id:
            plan = [{"provider": "jcsms", "tier": "手动指定", "tier_low": 0, "tier_high": 0, "code_id": int(args.code_id), "price": 0.0, "available": 0}]
        else:
            stores = jcsms.pick_store(args.project_id, max_price=boundaries[-1] if boundaries else 2.0)
            stores.sort(key=lambda x: float(x.get("price") or 9e9))
            lo = 0.0
            for hi in boundaries:
                picked = []
                for st in stores:
                    price = float(st.get("price") or 9e9)
                    if (price > lo or lo == 0.0) and price <= hi + 1e-9 and not any(p["code_id"] == int(st["code_id"]) for p in plan):
                        picked.append(st)
                        if len(picked) >= max(1, args.lines_per_tier):
                            break
                for st in picked:
                    plan.append({"provider": "jcsms", "tier": f"{lo:g}-{hi:g}", "tier_low": lo, "tier_high": hi,
                                 "code_id": int(st["code_id"]), "price": float(st["price"]),
                                 "available": int(st.get("available_number") or 0)})
                lo = hi
    if not plan:
        log("没有符合价格档位的可用线路")
        return 1
    if combined:
        log("组合线路计划（便宜档位优先 → 豪猪兜底）：" + " | ".join(
            f"[{p['provider']}/{p['tier']}] sid={p['project_id']}"
            + (f" code_id={p['code_id']}" if p["provider"] == "jcsms" else "")
            + (f" ¥{p['price']:.2f}" if p["price"] else " ¥?") for p in plan))
    elif args.provider == "haozhuma":
        log(f"线路计划：[haozhuma] sid={args.project_id}")
    else:
        log("线路计划（便宜档位优先）：" + " | ".join(
            f"[{p['tier']}] code_id={p['code_id']} ¥{p['price']:.2f} 库存{p['available']}" for p in plan))
    if args.plan:
        return 0

    os.makedirs(os.path.dirname(args.ledger), exist_ok=True)
    done, failed = 0, 0
    inviter_code = (args.invite_code or "").strip()
    for i in range(args.count):
        log(f"===== 第 {i + 1}/{args.count} 个账号 =====（invite_code={inviter_code or '无'}）")
        res = None
        attempts = list(plan) if not args.code_id else plan
        last_timeout = False
        for idx, line in enumerate(attempts):
            if idx > 0:
                if args.code_id:
                    break
                if last_timeout:
                    log(f"上一档接不到码 → 升档到 [{line['tier']}]（等 {int(args.tier_wait)} 秒）...")
                    time.sleep(max(0.0, args.tier_wait))
                else:
                    log(f"换下一档线路 [{line['tier']}]（线路占满/下线，不等待）...")
                    time.sleep(1.5)
            attempt_args = argparse.Namespace(**vars(args))
            attempt_args.code_id = int(line.get("code_id") or 0)
            attempt_args.tier = line["tier"]
            attempt_args.tier_price = line["price"]
            client = jcsms
            if line.get("provider") == "haozhuma":
                attempt_args.provider = "haozhuma"
                attempt_args.project_id = int(line.get("project_id") or args.project_id)
                client = hz_client if hz_client is not None else jcsms
            elif line.get("provider") == "jcsms" and line.get("project_id"):
                attempt_args.provider = "jcsms"
                attempt_args.project_id = int(line["project_id"])
                attempt_args.engine = "card"
            # 上游 /api/iam/v1/sms/send 有发码频控：实测 8 分钟一条可以连续 4 条，第 5 条（30 分钟内）吃
            # 429 COMMON_RATE_LIMITED。碰到 429 原地等 ratelimit_wait 秒再重试同一线路（号码已释放、不扣费）。
            # 另外 +852 的 8 位号里有些号段会被上游判 "phone number invalid"（7074…/473… 实测被拒，98… 通过）：
            # 这种号释放不扣费，立即换同线路的另一个号重试（最多 12 次）。
            limited_retries = 0
            badphone_retries = 0
            while True:
                res = do_register(attempt_args, client, invite_code=inviter_code)
                with open(args.ledger, "a", encoding="utf-8") as fh:
                    fh.write(json.dumps(res, ensure_ascii=False) + "\n")
                if res.get("ok"):
                    break
                err = str(res.get("error") or "")
                limited = ("HTTP 429" in err) or ("COMMON_RATE_LIMITED" in err)
                if limited and limited_retries < 2 and getattr(args, "ratelimit_wait", 0) > 0:
                    limited_retries += 1
                    log(f"发码被限流 429 → 等 {int(args.ratelimit_wait)} 秒后重试同一线路 [{line['tier']}]（第 {limited_retries} 次重试）")
                    time.sleep(float(args.ratelimit_wait))
                    continue
                if ("phone number invalid" in err) and badphone_retries < 12:
                    badphone_retries += 1
                    log(f"上游判号码无效（HK 号段不支持？）→ 立即换号重试同线路 [{line['tier']}]（第 {badphone_retries} 次）")
                    time.sleep(1.0)
                    continue
                break
            if res.get("ok"):
                break
            err = str(res.get("error") or "")
            more = idx + 1 < len(attempts) and not args.code_id
            if more and ("取码超时" in err):
                last_timeout = True
                continue
            if more and ("取号失败" in err or "已被占满" in err or "已下线" in err):
                last_timeout = False  # 这条线路取不到号：立刻换下一条
                continue
            break
        if res and res.get("ok"):
            done += 1
            if args.chain:
                nxt = res.get("invite_code") or ""
                if nxt:
                    inviter_code = nxt
                else:
                    log("警告：新号没拿到 invite_code，下一个号沿用上一个邀请码")
        else:
            failed += 1
            if not args.keep_going:
                break
            log(f"第 {i + 1} 个账号失败（{str((res or {}).get('error') or '')[:80]}），--keep-going 继续下一个")
        if i + 1 < args.count:
            gap = max(65.0, float(getattr(args, "tier_wait", 65.0) or 65.0))
            log(f"等待 {int(gap)} 秒再发下一个（上游发码频控；实测 65s 会 429，300s 稳）...")
            time.sleep(gap)
    log(f"完成：成功 {done}，失败 {failed}")
    return 0 if done else 1


if __name__ == "__main__":
    sys.exit(main())
