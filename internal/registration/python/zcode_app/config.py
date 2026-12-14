"""Load registration provider settings; inherited environment values win."""

import os
from dataclasses import dataclass

from .storage.paths import DATA_DIR

ENV_PATH = str(DATA_DIR / ".env")


def load(path=ENV_PATH):
    """把 .env 里的键值读进 os.environ，返回实际写入的条数。"""
    if not os.path.isfile(path):
        return 0
    count = 0
    with open(path, encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            key, value = line.split("=", 1)
            key = key.strip()
            value = value.strip().strip('"').strip("'")
            if key and key not in os.environ:
                os.environ[key] = value
                count += 1
    return count


@dataclass(frozen=True)
class Settings:
    mail_provider: str
    network: str
    proxy_url: str

    @classmethod
    def from_environment(cls):
        mail = os.environ.get("MAIL_PROVIDER", "buzz").strip().lower() or "buzz"
        if mail not in ("auto", "cf", "buzz", "mailtm"):
            raise ValueError("MAIL_PROVIDER 只能是 auto、cf、buzz、mailtm")
        mode = os.environ.get("ZAI_USE_PROXY", "0").strip().lower()
        if mode not in ("0", "1", "pool"):
            raise ValueError("ZAI_USE_PROXY 只能是 0、1、pool")
        url = os.environ.get("ZAI_PROXY_URL", "").strip()
        network = "url" if url else {"0": "direct", "1": "provider", "pool": "pool"}[mode]
        provider = os.environ.get("PROXY_PROVIDER", "nov").strip().lower()
        if provider not in ("nov", "kdl"):
            raise ValueError("PROXY_PROVIDER 只能是 nov、kdl")
        return cls(mail, network, url)
