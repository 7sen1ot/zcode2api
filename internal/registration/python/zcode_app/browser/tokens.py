import base64
import json
import uuid
import secrets
import asyncio
from typing import Optional, Dict, Any

import requests


async def request_json(method: str, url: str, **kwargs: Any) -> Any:
    """Keep blocking requests and response parsing off the event loop."""
    kwargs.setdefault("timeout", 10)

    def send():
        response = requests.request(method, url, **kwargs)
        response.raise_for_status()
        return response.json()

    return await asyncio.to_thread(send)


def parse_jwt_sub(token: str) -> str:
    """Extracts sub or user_id or id from JWT payload without verification."""
    try:
        parts = token.split(".")
        if len(parts) >= 2:
            payload = parts[1]
            rem = len(payload) % 4
            if rem > 0:
                payload += "=" * (4 - rem)
            data = json.loads(base64.urlsafe_b64decode(payload.encode('utf-8')))
            return str(data.get("sub") or data.get("user_id") or data.get("id") or "")
    except Exception:
        pass
    return ""

def generate_device_mid(sub_or_jwt: str) -> str:
    """Match D3-vin/Zcode2Api's UUIDv5 (DNS, zcode-gw.<sub>) to avoid device-change risk."""
    if not sub_or_jwt:
        return ""
    name = sub_or_jwt
    sub = parse_jwt_sub(sub_or_jwt)
    if sub:
        name = sub
    return str(uuid.uuid5(uuid.NAMESPACE_DNS, f"zcode-gw.{name}"))

async def fetch_zcode_cli_token(page, requests_proxy: Optional[str] = None) -> Optional[Dict[str, Any]]:
    """Obtain CLI credentials using the active browser session and supplied HTTP proxy."""
    poll_token = secrets.token_hex(32)
    req_kwargs = {"timeout": 10}
    if requests_proxy:
        req_kwargs["proxies"] = {"http": requests_proxy, "https": requests_proxy}
        
    try:
        init_res = await request_json(
            "POST", "https://zcode.z.ai/api/v1/oauth/cli/init",
            headers={
                "Content-Type": "application/json",
                "Authorization": f"Bearer {poll_token}"
            },
            json={"provider": "zai"},
            **req_kwargs
        )
        
        print('   [cli] init code=', init_res.get('code'),
              '| msg=', str(init_res.get('message') or init_res.get('msg') or '')[:60])
        if init_res.get("code") != 0 or "data" not in init_res:
            return None
            
        flow_id = init_res["data"]["flow_id"]
        authorize_url = init_res["data"]["authorize_url"]
        
        await page.goto(authorize_url, wait_until="domcontentloaded", timeout=25000)
        await page.wait_for_timeout(2000)
        print('   [cli] 授权页:', page.url[:90])
        print('   [cli] 正文:', (await page.inner_text('body'))[:110].replace(chr(10), ' | '))
        
        try:
            await page.evaluate("""() => {
                document.querySelectorAll('[role=checkbox]').forEach(el => {
                    if (el.getAttribute('aria-checked') !== 'true') el.click();
                });
                const cb = document.querySelector("input[type=checkbox]");
                if (cb) {
                    cb.checked = true;
                    cb.dispatchEvent(new Event("change", { bubbles: true }));
                    cb.dispatchEvent(new Event("input", { bubbles: true }));
                }
            }""")
            await page.wait_for_timeout(300)
            cb_checked = await page.evaluate("() => document.querySelector('input[type=checkbox]')?.checked")
            if not cb_checked:
                label = page.locator("label:has(input[type='checkbox'])").first
                if await label.is_visible():
                    await label.click()
                    await page.wait_for_timeout(300)
        except Exception:
            pass
            
        try:
            btn = page.locator("button:has-text('Continue'), button:has-text('继续'), button:has-text('授权'), button:has-text('确定')").first
            if await btn.is_visible():
                await btn.click()
                await page.wait_for_timeout(2500)
        except Exception:
            pass
            
        for _ in range(12):
            poll_res = await request_json(
                "GET", f"https://zcode.z.ai/api/v1/oauth/cli/poll/{flow_id}",
                headers={"Authorization": f"Bearer {poll_token}"},
                **req_kwargs
            )
            data = poll_res.get("data", {})
            print('   [cli] poll:', data.get('status'), '| 有token:', bool(data.get('token')))
            if data.get("status") == "ready" and data.get("token"):
                cli_jwt = data["token"]
                access_token = (data.get("zai") or {}).get("access_token", "")
                sub = parse_jwt_sub(cli_jwt)
                device_mid = generate_device_mid(sub or cli_jwt)
                return {
                    "credential_source": "oauth_cli",
                    "cli_jwt": cli_jwt,
                    "access_token": access_token,
                    "refresh_token": (data.get("zai") or {}).get("refresh_token", ""),
                    "sub": sub,
                    "device_mid": device_mid
                }
            await asyncio.sleep(1.5)
            
    except Exception as e:
        print(f"[ZCode OAuth Error] {e}")
        
    return None
