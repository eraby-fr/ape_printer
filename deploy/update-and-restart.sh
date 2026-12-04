#!/usr/bin/env bash
# Met à jour le service d'impression sur origin/main, reconstruit l'image et redémarre,
# puis attend que le conteneur soit "healthy". Usage : deploy/update-and-restart.sh
set -euo pipefail
APP_DIR="$(cd "$(dirname "$0")/.." && pwd)"
COMPOSE=(docker compose --project-directory "$APP_DIR" -f "$APP_DIR/docker-compose.yml")
log() { printf "%s %s\n" "$(date -Iseconds)" "$*"; }

cd "$APP_DIR"
[[ -f .env ]] || { log "ERREUR: .env absent (cp .env.example .env, puis le remplir)."; exit 1; }

log "Mise à jour du dépôt…"
git fetch origin
git checkout main
git pull --ff-only origin main
log "HEAD=$(git rev-parse --short HEAD) $(git log -1 --pretty=%s)"

# Construire avant d'arrêter : le service reste disponible pendant la compilation.
log "Construction de l'image…"
"${COMPOSE[@]}" build
log "Redémarrage…"
"${COMPOSE[@]}" up -d --remove-orphans

for i in $(seq 1 30); do
  status="$(docker inspect ape-print --format '{{.State.Health.Status}}' 2>/dev/null || echo missing)"
  log "santé=$status ($i/30)"
  if [[ "$status" == "healthy" ]]; then
    docker image prune -f >/dev/null
    log "Service d'impression à jour et redémarré."
    exit 0
  fi
  sleep 2
done
log "ERREUR: le conteneur n'est pas healthy."
"${COMPOSE[@]}" logs --tail 40
exit 1
