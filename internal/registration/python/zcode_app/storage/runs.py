"""Paths for a job whose directory and console log are owned by Go."""
from dataclasses import dataclass
from pathlib import Path

from .paths import RUNS_DIR, LOGS_DIR, output_path


@dataclass
class RunWorkspace:
    directory: Path

    @property
    def log_file(self):
        relative = self.directory.resolve().relative_to(RUNS_DIR.resolve())
        return output_path(LOGS_DIR / ("-".join(relative.parts) + ".log"))

    @property
    def result_file(self):
        return output_path(self.directory / "result.json")

    @property
    def profile(self):
        return self.directory / "browser"
