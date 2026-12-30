declared_go=$(sed -e 's/#.*//' .config/qits/release.yml \
  | grep -E 'type:[[:space:]]*"?go"?[[:space:]]*(,|}|$)' || true)
flow=$(printf '%s\n' "$declared_go" \
  | grep -E '^[[:space:]]*-[[:space:]]*\{[[:space:]]*type:[[:space:]]*go[[:space:]]*,.*\}[[:space:]]*$' || true)
count=$(printf '%s' "$declared_go" | grep -c . || true)
readable=$(printf '%s' "$flow" | grep -c . || true)
if [ "$count" != "$readable" ]; then
  echo "release.yml declares $count go artifact(s) and only $readable is spelled as one flow line." >&2
  echo "Spell each as '- { type: go, name: <module>, path: <dir>, sbom: <dir>/.sbom/sbom.json }'." >&2
  exit 1
fi
