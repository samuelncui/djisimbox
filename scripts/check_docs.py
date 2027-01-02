#!/usr/bin/env python3
"""Check a repository's documents: links, anchors, the AGENTS.md map, and its size.

Copy this file into the repository and run it from the check command:
  python3 check_docs.py [repository]
It reads tracked files only and changes nothing.
"""
import os, posixpath, re, subprocess, sys

MAX_LINES = 150


def slug(heading):
    text = re.sub(r"[`*]|\[([^\]]*)\]\([^)]*\)", lambda m: m.group(1) or "", heading.strip()).lower()
    return re.sub(r"[^\w\- ]", "", text).replace(" ", "-")


def prose(text):
    return re.sub(r"^(```|~~~).*?^\1", "", text, flags=re.S | re.M)


def main():
    root = os.path.abspath(sys.argv[1] if len(sys.argv) > 1 else ".")
    files = subprocess.run(["git", "-C", root, "ls-files", "-z"], capture_output=True, text=True, check=True).stdout.split("\0")
    files = [f for f in files if f and os.path.isfile(os.path.join(root, f))]
    texts = {f: open(os.path.join(root, f), encoding="utf-8", errors="replace").read() for f in files if f.endswith(".md")}
    known, bad = set(files) | {os.path.dirname(f) for f in files}, []
    for f in list(known):
        while os.path.dirname(f):
            f = os.path.dirname(f)
            known.add(f)
    anchors = {f: {slug(h) for h in re.findall(r"^#+ (.+)$", prose(t), re.M)} for f, t in texts.items()}
    linked = {}
    for f, t in texts.items():
        for target in re.findall(r"\]\(<?([^)>\s]+)>?(?: \"[^\"]*\")?\)", prose(t)):
            if re.match(r"[a-z][a-z0-9+.-]*:|/", target):
                continue
            path, _, anchor = target.partition("#")
            to = posixpath.normpath(posixpath.join(posixpath.dirname(f), path)) if path else f  # as git writes paths, on Windows too
            if to not in known and to != ".":
                bad.append(f"{f}: link to missing {target}")
            elif anchor and to in anchors and re.sub(r"-\d+$", "", anchor) not in anchors[to] and anchor not in anchors[to]:
                bad.append(f"{f}: no heading for {target}")
            linked.setdefault(f, set()).add(to)
    agents = texts.get("AGENTS.md")
    if agents is None:
        bad.append("AGENTS.md is missing")
    else:
        if agents.count("\n") > MAX_LINES:
            bad.append(f"AGENTS.md has {agents.count(chr(10))} lines, more than {MAX_LINES}")
        named = {p.split("#")[0].rstrip("/") for p in re.findall(r"^\| *`([^`]+)`", agents, re.M) if "<" not in p and "*" not in p}
        for p in sorted(named):
            ignored = subprocess.run(["git", "-C", root, "check-ignore", "-q", p]).returncode == 0
            if p not in known and not ignored:
                bad.append(f"AGENTS.md: the map names {p}, which does not exist")
        reach, todo = set(), ["AGENTS.md"]
        while todo:
            f = todo.pop()
            for to in linked.get(f, ()):
                if to in texts and to not in reach:
                    reach.add(to)
                    todo.append(to)
        for f in sorted(texts):
            if f.startswith("docs/") and f not in reach and not any(f == p or f.startswith(p + "/") for p in named):
                bad.append(f"{f}: neither the map nor a linked document leads to it")
    bad += [f"{f}: Claude Code reads it instead of AGENTS.md" for f in files if os.path.basename(f) in ("CLAUDE.md", "CLAUDE.local.md")]
    print("\n".join(bad) if bad else f"{len(texts)} documents ok")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
