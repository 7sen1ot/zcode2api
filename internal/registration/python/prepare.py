"""Prepare Python clients for the Playwright runtime selected in Settings."""
import contextlib
import importlib.metadata
import importlib.util
import json
from pathlib import Path
import platform
import re
import subprocess
import sys

sys.dont_write_bytecode = True


def main():
    options = json.load(sys.stdin)
    version = options["playwright_version"]
    # BrowserType.connect requires matching major/minor versions. Node and
    # Python do not necessarily publish the same patch releases.
    match = re.match(r"^(\d+)\.(\d+)(?:\.|$)", version)
    if match is None:
        raise ValueError("无法识别设置页的 Playwright 版本: " + version)
    major, minor = map(int, match.groups())
    requirement = f"playwright>={major}.{minor}.0,<{major}.{minor + 1}.0"
    target = Path(options["packages"]) / (sys.implementation.cache_tag + "-" + platform.machine())
    if target.is_dir():
        sys.path.insert(0, str(target))
    needed = []
    try:
        installed = re.match(r"^(\d+)\.(\d+)(?:\.|$)", importlib.metadata.version("playwright"))
        if installed is None or tuple(map(int, installed.groups())) != (major, minor):
            needed.append(requirement)
    except importlib.metadata.PackageNotFoundError:
        needed.append(requirement)
    clients = {}
    for line in Path(__file__).with_name("requirements.txt").read_text(encoding="utf-8").splitlines():
        requirement = line.partition("#")[0].strip()
        if requirement:
            package = re.match(r"[\w-]+", requirement).group()
            module = {"playwright": "playwright.async_api", "Pillow": "PIL.Image"}.get(package, package)
            clients[module] = requirement
    for module, requirement in clients.items():
        if module == "playwright.async_api":
            continue
        try:
            missing = importlib.util.find_spec(module) is None
        except ModuleNotFoundError:
            missing = True
        if missing:
            needed.append(requirement)
    if needed:
        target.mkdir(parents=True, exist_ok=True)
        print("准备注册用 Python 客户端：" + ", ".join(needed), file=sys.stderr)
        subprocess.run([sys.executable, "-m", "pip", "install", "--disable-pip-version-check",
                        "--no-input", "--upgrade", "--target", str(target), *needed],
                       stdout=sys.stderr, stderr=sys.stderr, check=True)
    # Import in a fresh interpreter so upgraded modules are not read from the
    # current process's import cache. The browser stays owned by Settings' Node SDK.
    code = "import sys; sys.path.insert(0, sys.argv[1]); import " + ", ".join(clients)
    subprocess.run([sys.executable, "-B", "-c", code, str(target)],
                   stdout=sys.stderr, stderr=sys.stderr, check=True)
    subprocess.run([sys.executable, "-B", str(Path(__file__).with_name("check_browser.py")), str(target)],
                   stdout=sys.stderr, stderr=sys.stderr, check=True)
    return {"ok": True, "packages": str(target)}


if __name__ == "__main__":
    try:
        with contextlib.redirect_stdout(sys.stderr):
            result = main()
    except Exception as exc:
        result = {"ok": False, "error": str(exc)}
    print(json.dumps(result, ensure_ascii=False))
