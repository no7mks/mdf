"""仓库相对、按路径段匹配的 glob。"""
from fnmatch import fnmatchcase
from functools import lru_cache


def glob(path, pattern):
    parts, tokens = path.split("/"), pattern.split("/")
    @lru_cache(maxsize=None)
    def matches(i, j):
        if j == len(tokens):
            return i == len(parts)
        if tokens[j] == "**":
            return matches(i, j + 1) or (i < len(parts) and matches(i + 1, j))
        return i < len(parts) and fnmatchcase(parts[i], tokens[j]) and matches(i + 1, j + 1)
    return matches(0, 0)
