# Embedded by the launcher and run with isolated startup and no site hooks.
import os
import re
import stat
import sys


MAX_INVENTORY_BYTES = 64 * 1024
MAX_REQUIREMENTS_BYTES = 64 * 1024
MAX_SOURCE_BYTES = 256 * 1024 * 1024  # The staged tree's allocation limit.
COMPILE_FAILED = 20
DEPENDENCY_UNAVAILABLE = 21

DIRECTORY_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
FILE_FLAGS = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
DECLARATION = re.compile(r"([a-zA-Z0-9](?:[a-zA-Z0-9._-]*[a-zA-Z0-9])?)==([a-zA-Z0-9][a-zA-Z0-9.!+_-]*)")


def read_file(path, limit, parent=None):
    with open(os.open(path, FILE_FLAGS, dir_fd=parent), "rb") as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_size > limit:
            raise ValueError("invalid input file")
        data = stream.read(info.st_size + 1)
        if len(data) != info.st_size:
            raise ValueError("input file size changed")
        return data


def declarations(raw):
    entries = {}
    for line in raw.decode("ascii").split("\n"):
        # A comment starts the line or follows horizontal whitespace.
        line, hash_mark, _ = line.removesuffix("\r").partition("#")
        if hash_mark and line and line[-1] not in " \t":
            raise ValueError("unsupported dependency comment")
        line = line.strip(" \t")
        if not line:
            continue
        match = DECLARATION.fullmatch(line)
        if not match:
            raise ValueError("unsupported dependency declaration")
        name, version = match.groups()
        name = re.sub(r"[-_.]+", "-", name).lower()
        if name in entries:
            raise ValueError("invalid dependency declaration")
        entries[name] = version
    return entries


def staged_requirements(stage):
    try:
        raw = read_file("requirements.txt", MAX_REQUIREMENTS_BYTES, stage)
    except FileNotFoundError:
        return {}
    return declarations(raw)


def staged_source(stage, path):
    parts = path.split("/")
    parent = os.dup(stage)
    try:
        for directory in parts[:-1]:
            child = os.open(directory, DIRECTORY_FLAGS, dir_fd=parent)
            os.close(parent)
            parent = child
        return read_file(parts[-1], MAX_SOURCE_BYTES, parent)
    finally:
        os.close(parent)


def main():
    stage_path, inventory_path, *sources = sys.argv[1:]
    inventory = declarations(read_file(inventory_path, MAX_INVENTORY_BYTES))
    stage = os.open(stage_path, DIRECTORY_FLAGS)
    try:
        requirements = staged_requirements(stage)
        if any(inventory.get(name) != version for name, version in requirements.items()):
            return DEPENDENCY_UNAVAILABLE

        failed = False
        for path in sources:
            source = staged_source(stage, path)
            try:
                compile(source, "<holdout-source>", "exec", dont_inherit=True)
            except SyntaxError:
                # A later unreadable source still makes this build indeterminate.
                failed = True
        return COMPILE_FAILED if failed else 0
    finally:
        os.close(stage)


sys.exit(main())
