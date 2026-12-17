"""One registration attempt, supervised by the Go account task manager."""
import asyncio
import json
import os
from pathlib import Path
import sys

sys.dont_write_bytecode = True
os.environ["PYTHONDONTWRITEBYTECODE"] = "1"


def main():
    options = json.load(sys.stdin)
    # Load provider credentials before importing modules that read environment
    # variables at import time. No configuration is read from the source project.
    from zcode_app.config import Settings, load
    load(options["env_path"])
    for key, value in options.get("environment", {}).items():
        os.environ[key] = value
    if options.get("python_packages"):
        sys.path.insert(0, options["python_packages"])
    if options.get("network") == "url" and not os.environ.get("ZAI_PROXY_URL", "").strip():
        raise ValueError("network=url 需要 proxy_url 或注册配置中的 ZAI_PROXY_URL")
    # Fail before creating a mailbox if a prepared client has become unavailable.
    from zcode_app.exit_codes import RUNTIME_DEPENDENCY_MISSING
    try:
        import playwright.async_api
        import requests
    except ModuleNotFoundError as exc:
        if exc.name not in ("playwright", "playwright.async_api", "requests"):
            raise
        print(f"注册运行环境依赖缺失: {exc}", file=sys.stderr)
        return RUNTIME_DEPENDENCY_MISSING
    from zcode_app.workflow import register
    from zcode_app.storage.paths import RUNS_DIR
    from zcode_app.storage.runs import RunWorkspace
    directory = Path(options["workspace"]).resolve()
    if RUNS_DIR.resolve() not in directory.parents or not directory.is_dir():
        raise ValueError("注册工作目录必须位于本项目的注册数据目录内")
    return asyncio.run(register(Settings.from_environment(), RunWorkspace(directory)))


if __name__ == "__main__":
    raise SystemExit(main())
