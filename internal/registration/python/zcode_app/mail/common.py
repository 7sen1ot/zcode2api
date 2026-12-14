"""Mailbox message loading and verification-link extraction."""
import re


VERIFY_RE = re.compile(r"https://chat\.z\.ai/auth/verify_email\?[^\s\"'<>\\]+")


def rebuild_verify_link(text, email=""):
    token = re.search(r"token=(verify-[A-Za-z0-9\-]+)", text)
    if not token:
        return ""
    params = ["token=" + token.group(1)]
    for key, fallback in (("email", email), ("username", "")):
        found = re.search(rf"{key}=([A-Za-z0-9._%+@\-]+)", text)
        value = found.group(1) if found else fallback
        if value:
            params.append(key + "=" + value)
    return "https://chat.z.ai/auth/verify_email?" + "&".join(params)


def collect_verify_links(node, found):
    if isinstance(node, str):
        for match in VERIFY_RE.finditer(node):
            found.append(match.group(0).replace("&amp;", "&"))
    elif isinstance(node, dict):
        for value in node.values():
            collect_verify_links(value, found)
    elif isinstance(node, list):
        for item in node:
            collect_verify_links(item, found)


def load_full_messages(inbox, list_messages, message_detail, limit=10, proxies=None):
    out = []
    for header in list_messages(inbox, limit=limit, proxies=proxies):
        detail = {}
        if header.get("id"):
            try:
                detail = message_detail(inbox, header["id"], proxies=proxies)
            except Exception as exc:
                print("  取全文失败:", str(exc)[:60])
        out.append((header, detail or header))
    return out
