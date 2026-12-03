# The factory's own words in the language of FACTORY_LANG (zh, the default, or ja): t "<中文>" → the translation from
# factory/i18n/<lang>.tsv, or the text itself (zh, or not in the catalog). Format strings: printf "$(t '… %s …')" x.
# (Catalog and rules: factory/i18n/i18n.go.)
FACTORY_I18N_DIR=${FACTORY_I18N_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../../factory/i18n" && pwd)}
t() {
  local lang=${FACTORY_LANG:-zh} cat
  cat=$FACTORY_I18N_DIR/$lang.tsv
  if [[ $lang == zh || ! -f $cat ]]; then printf '%s' "$1"; return; fi
  I18N_KEY=$1 awk -F'\t' 'BEGIN { k = ENVIRON["I18N_KEY"] } $1 == k { printf "%s", $2; found = 1; exit } END { if (!found) printf "%s", k }' "$cat"
}
