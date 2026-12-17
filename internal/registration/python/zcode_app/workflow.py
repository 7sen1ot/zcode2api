"""Coordinate one registration attempt and report its result to the Go task manager."""
import asyncio
import os
import shutil
import time
import traceback
from dataclasses import asdict, dataclass

from .mail.service import MailService
from .proxy.connection import connect
from .storage.accounts import save_account
from .storage.files import write_json
from .browser.session import RegistrationBridgeError, RegistrationBrowserError
from .exit_codes import RESULT_WRITE_FAILED


@dataclass
class RegistrationResult:
    exit_code: int
    run_directory: str
    email: str = ""
    auth_file: str = ""
    error: str = ""
    elapsed_seconds: float = 0
    stop_scope: str = "none"

    def to_dict(self):
        return asdict(self)


def _finish(result, workspace, started):
    result.elapsed_seconds = round(time.monotonic() - started, 2)
    try:
        write_json(workspace.result_file, result.to_dict())
    except OSError:
        traceback.print_exc()
        raise SystemExit(RESULT_WRITE_FAILED)
    finally:
        if workspace.profile.is_dir():
            shutil.rmtree(workspace.profile, ignore_errors=True)
    print("账号凭证:", result.auth_file or "未生成")
    print("日志:", workspace.log_file)


def _save_success(result, account):
    if result.exit_code != 0:
        return
    if account is None:
        result.exit_code = 1
        result.error = "流程未返回 CLI OAuth 凭证"
        return
    result.auth_file = str(save_account(account))


async def register(settings, workspace):
    started = time.monotonic()
    result = RegistrationResult(1, str(workspace.directory))
    opening_connection = True
    try:
        from .browser.registration import register as browser_register
        async with connect(settings) as network:
            opening_connection = False
            from .storage import ip_ledger
            if network.browser_proxy is None:
                from .proxy.egress import current_ip
                network.egress_ip, country, isp = current_ip()
                print(f"本机出口: {network.egress_ip} {country} {isp}")
            else:
                print("代理出口:", network.egress_ip or "探测不可用")
            blocked, reason = ip_ledger.burned(network.egress_ip)
            if blocked and os.environ.get("ZAI_ALLOW_BURNED") != "1":
                result.exit_code = 3
                result.stop_scope = "batch" if network.shared_egress else "job"
                result.error = reason
            else:
                mail = MailService(settings.mail_provider, network.requests_proxies)
                inbox = mail.create_inbox()
                result.email = inbox["address"]
                result.exit_code, account = await browser_register(inbox, mail, network)
                if result.exit_code in (3, 5):
                    result.stop_scope = "batch" if network.shared_egress else "job"
                if result.exit_code != 0 and not result.error:
                    blocked, reason = ip_ledger.burned(network.egress_ip)
                    result.error = reason if blocked else {
                        3: "注册出口不可用，请检查网络与代理节点",
                        4: "注册滑块验证未通过",
                        5: "上游注册接口限流，请更换未限流出口后重试",
                    }.get(result.exit_code, "注册未完成，请查看对应日志")
                _save_success(result, account)
    except (KeyboardInterrupt, asyncio.CancelledError):
        result.exit_code = 130
        result.error = "用户中断"
        raise
    except RegistrationBridgeError as exc:
        result.exit_code = 1
        result.stop_scope = "job"
        result.error = str(exc)
        print(result.error)
    except ImportError:
        traceback.print_exc()
        result.exit_code = 1
        result.stop_scope = "job"
        result.error = "注册模块导入失败，请查看日志"
        print(result.error)
    except RegistrationBrowserError as exc:
        result.exit_code = 2
        result.stop_scope = "batch"
        result.error = f"注册运行环境不可用: {exc}"
        print(result.error)
    except Exception as exc:
        result.exit_code = 2 if opening_connection else 1
        result.stop_scope = "batch" if opening_connection else "none"
        result.error = f"{type(exc).__name__}: {exc}"
        print("运行中断:", result.error)
    finally:
        _finish(result, workspace, started)
    return result.exit_code
