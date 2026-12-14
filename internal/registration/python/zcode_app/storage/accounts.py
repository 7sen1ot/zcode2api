"""Persist the native account export before handing it to the Go importer."""
import hashlib
import json
import re
from uuid import uuid4

from .files import write_json
from .paths import ACCOUNTS_DIR


def build_account_transfer(account: dict) -> dict:
    zcode = account.get("zcode")
    if not isinstance(zcode, dict) or zcode.get("credential_source") != "oauth_cli":
        raise ValueError("未取得经 CLI OAuth 流程确认的凭证，拒绝导出")
    for field in ("cli_jwt", "sub", "device_mid"):
        if not isinstance(zcode.get(field), str) or not zcode[field].strip():
            raise ValueError("CLI OAuth 凭证缺少有效字段: " + field)
    if not isinstance(account.get("email"), str) or not account["email"].strip():
        raise ValueError("CLI OAuth 凭证缺少账号邮箱")
    tokens = {
        "zcode_jwt": zcode["cli_jwt"].strip(),
        "active_provider": "zai",
        "session_revision": str(uuid4()),
        "provider_user_info": json.dumps({"email": account["email"]}, ensure_ascii=False),
    }
    access = zcode.get("access_token")
    if isinstance(access, str) and access.strip():
        tokens.update(oauth_access=access.strip(), provider_access_token=access.strip(),
                      provider_access_kind="oauth")
    refresh = zcode.get("refresh_token")
    if isinstance(refresh, str) and refresh.strip():
        tokens["refresh_token"] = refresh.strip()
    return {
        "format": "zcode2api-accounts", "version": 1,
        "accounts": [{"label": account["email"], "family": "zai",
                      "device_mid": zcode["device_mid"].strip(), "tokens": tokens}],
    }


def account_key(email):
    readable = re.sub(r"[^a-zA-Z0-9._-]", "_", email)[:80]
    digest = hashlib.sha256(email.encode("utf-8")).hexdigest()[:12]
    return readable + "-" + digest


def save_account(account):
    credential = build_account_transfer(account)
    path = ACCOUNTS_DIR / ("zcode2api-account-" + account_key(account["email"]) + ".json")
    return write_json(path, credential)
