"""The factory's own words in the language of FACTORY_LANG (zh, the default, or ja): T("<中文>") → the translation
from factory/i18n/<lang>.tsv, or the text itself. Format strings use str.format: T("… {} …").format(x).
(Catalog and rules: factory/i18n/i18n.go.)"""
import os

_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "factory", "i18n")
_cat = None


def _catalog():
    global _cat
    if _cat is None:
        _cat = {}
        lang = os.environ.get("FACTORY_LANG") or "zh"
        path = os.path.join(_DIR, lang + ".tsv")
        if lang != "zh" and os.path.exists(path):
            with open(path, encoding="utf-8") as f:
                for line in f:
                    line = line.rstrip("\n")
                    if line and not line.startswith("#") and "\t" in line:
                        k, v = line.split("\t", 1)
                        _cat[k] = v
    return _cat


def T(s):
    return _catalog().get(s, s)
