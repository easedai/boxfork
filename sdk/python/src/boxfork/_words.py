"""The words of the messages that a person reads."""

from __future__ import annotations

from typing import Union


def count(n: Union[int, float], one: str, many: str) -> str:
    """n with one after it where n is 1, and with many otherwise: "1 sandbox", "2 sandboxes"."""
    shown = "%g" % n if isinstance(n, float) else str(n)
    return "%s %s" % (shown, one if n == 1 else many)
