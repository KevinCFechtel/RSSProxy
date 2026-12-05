"""Run RSSProxy regression tests against the actual, pinned Miniflux RSS parser.

The upstream checkout and parser binary are temporary test tools, not application
dependencies. No feed, enclosure or image URLs are fetched by these tests.
"""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile


# Reviewed: reader/itunes/itunes.go, reader/rss/{adapter,rss}.go,
# reader/media/media.go, model/enclosure.go and reader/processor/reading_time.go.
MINIFLUX_COMMIT = "f18d09dd98e4b0b9aaea09d6edb87b00b7e75120"
ROOT = Path(__file__).resolve().parents[2]


def run(*args, **kwargs):
    subprocess.run(args, check=True, **kwargs)


def main():
    with tempfile.TemporaryDirectory(prefix="rssproxy-miniflux-") as directory:
        work = Path(directory)
        run("git", "init", "--quiet", directory)
        run("git", "fetch", "--quiet", "--depth=1", "https://github.com/miniflux/v2.git",
            MINIFLUX_COMMIT, cwd=work)
        run("git", "checkout", "--quiet", "--detach", "FETCH_HEAD", cwd=work)
        adapter = work / "internal" / "rssproxycompat"
        adapter.mkdir()
        shutil.copyfile(ROOT / ".github/scripts/miniflux_parser.go", adapter / "main.go")
        binary = work / "rssproxy-miniflux-parser"
        run("go", "build", "-o", str(binary), "./internal/rssproxycompat", cwd=work)
        env = dict(os.environ, MINIFLUX_PARSER=str(binary))
        run("go", "test", "-race", "-count=1", "./internal/feed",
            "-run", "Test(ITunes|Podcast|NewsArtwork|GroupArtwork)", cwd=ROOT, env=env)


if __name__ == "__main__":
    main()
