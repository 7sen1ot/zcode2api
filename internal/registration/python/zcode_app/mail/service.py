"""Mailbox selection scoped to one task, with a uniform adapter contract."""
import importlib
import os
import time

MODULES = {"cf": "cloudflare", "buzz": "buzz", "mailtm": "mail_tm"}
ALIASES = {"cfmail": "cf", "cloudflare": "cf", "mail_tm": "mailtm"}


class MailService:
    def __init__(self, provider="buzz", proxies=None):
        if provider not in (*MODULES, "auto"):
            raise ValueError("未知邮箱后端: " + provider)
        self.provider = provider
        self.proxies = proxies

    def _backend(self, provider):
        name = ALIASES.get(provider, provider)
        if name not in MODULES:
            raise ValueError("未知邮箱后端: " + str(provider))
        return importlib.import_module("." + MODULES[name], __package__)

    def create_inbox(self, prefix=None):
        order = [self.provider] if self.provider != "auto" else ["buzz", "cf"]
        if self.provider == "auto" and not all(os.environ.get(key, "").strip() for key in
                ("CFMAIL_BASE_URL", "CFMAIL_ADMIN_PASSWORD", "CFMAIL_DOMAIN")):
            order.remove("cf")
        last = None
        for name in order:
            # buzz already owns its bounded backoff; do not multiply its retry loop.
            attempts = 1 if name == "buzz" else 2
            for attempt in range(attempts):
                try:
                    inbox = self._backend(name).create_inbox(prefix=prefix, proxies=self.proxies)
                    inbox["provider"] = name
                    return inbox
                except Exception as exc:
                    last = exc
                    print(f"  {name} 建箱失败 ({attempt + 1}/{attempts}): {type(exc).__name__}")
                    if attempt + 1 < attempts:
                        time.sleep(2)
        raise RuntimeError("邮箱服务不可用: " + str(last)[:120]) from last

    def list_messages(self, inbox, limit=10):
        return self._backend(inbox["provider"]).list_messages(inbox, limit=limit, proxies=self.proxies)

    def wait_verify_link(self, inbox, timeout=180, interval=4):
        return self._backend(inbox["provider"]).wait_verify_link(
            inbox, timeout=timeout, interval=interval, proxies=self.proxies)
