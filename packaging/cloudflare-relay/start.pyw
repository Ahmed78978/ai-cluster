"""Start the installed AI Cluster relay at Windows sign-in."""

import json
import os
from pathlib import Path
import sys

from supervise import main


install = Path(__file__).resolve().parent
private = Path(os.environ["LOCALAPPDATA"]) / "AICluster"
with (install / "relay-settings.json").open(encoding="utf-8-sig") as stream:
    settings = json.load(stream)

sys.argv[1:] = [
    "--aicluster", str(install / "aicluster.exe"),
    "--cloudflared", str(install / "cloudflared.exe"),
    "--token-file", str(private / "cloudflare-relay-link.key"),
    "--origin-key-file", str(private / "cloudflare-relay-origin-key.txt"),
    "--worker", settings["worker"],
]
with (private / "cloudflare-relay.log").open("a", encoding="utf-8", buffering=1) as log:
    sys.stdout = log
    sys.stderr = log
    raise SystemExit(main())
