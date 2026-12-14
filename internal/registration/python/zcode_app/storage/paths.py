"""Permanent output is limited to credentials and logs; work files are disposable."""
import os
from pathlib import Path

PROJECT_ROOT = Path(__file__).resolve().parents[2]
DATA_DIR = Path(os.environ.get("ZCODE2API_REGISTRATION_DATA_DIR", PROJECT_ROOT / "data")).resolve()
ACCOUNTS_DIR = DATA_DIR / "accounts"
LOGS_DIR = DATA_DIR / "logs"
RUNS_DIR = DATA_DIR / ".tmp"


def output_path(path):
    path = Path(path).resolve()
    if DATA_DIR.resolve() not in path.parents:
        raise ValueError("输出路径必须位于 data/ 内: " + str(path))
    path.parent.mkdir(parents=True, exist_ok=True)
    return path
