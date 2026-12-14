"""Inspect the machine network exit without depending on local account state."""
import requests


def current_ip(timeout=12):
    """本机当前出口 IP（不经过任何代理）。"""
    try:
        r = requests.get("http://ip-api.com/json/?fields=query,country,countryCode,isp",
                         timeout=timeout)
        d = r.json()
        if d.get("query"):
            return d["query"], d.get("country", ""), d.get("isp", "")
    except Exception:
        pass
    try:
        r = requests.get("https://api.ipify.org?format=json", timeout=timeout)
        return r.json().get("ip", ""), "", ""
    except Exception:
        return "", "", ""
