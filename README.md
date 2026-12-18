# APE Saint-Agathon — service d'impression

Page web (mobile → 4K) permettant aux membres de l'APE d'imprimer des PDF sur
l'Epson EcoTank ET-3956 du réseau local : glisser-déposer, options (recto-verso,
couleur, copies, pages, qualité, orientation), état de l'imprimante et niveaux d'encre,
ainsi que la **numérisation** (vitre ou chargeur 30 feuilles, recto-verso), le
téléchargement en PDF/JPEG et la **photocopie**.

Voir [REQUIREMENTS.md](REQUIREMENTS.md) pour les exigences détaillées.

## Architecture

- Un binaire Go unique (bibliothèque standard uniquement), front HTML/CSS/JS embarqué.
- L'ET-3956 n'accepte pas le PDF : le service le convertit en **PWG-raster** avec MuPDF
  (`mutool`), en appliquant lui-même copies, sélection de pages et rotation des versos.
  Voir [docs/ET-3956.md](docs/ET-3956.md) pour les constats faits sur l'imprimante réelle.
- Dialogue direct avec l'imprimante en **IPP** (AirPrint / IPP Everywhere), sans CUPS,
  et avec le scanner en **eSCL** (AirScan). Les pages JPEG sont assemblées en PDF par flux,
  sans décodage d'image : mémoire constante quelle que soit la résolution.
- Image Docker Alpine + MuPDF (~80 Mo), ~5 Mo de RAM au repos, ~40 Mo pendant une conversion.
- Le TLS est assuré par le reverse-proxy nginx existant.

## Déploiement

1. `git clone git@github.com:eraby-fr/ape_printer.git && cd ape_printer`
2. `cp .env.example .env`, puis y définir **`APE_USER_PASSWORD` et `APE_ADMIN_PASSWORD`**
   (8 caractères min. pour le premier, 12 pour l'admin, différents ; `openssl rand -base64 18`). Le service refuse de démarrer sans eux.
   Ajuster `APE_PORT` si 8080 est pris, et `APE_TRUSTED_PROXIES` à l'adresse d'où nginx se connecte.
3. `docker compose up -d --build`
4. nginx (root) : installer [`deploy/nginx-ape-print.conf`](deploy/nginx-ape-print.conf)
   (port d'écoute, certificats et `proxy_pass` à adapter), puis `nginx -t && systemctl reload nginx`.
5. Se connecter avec le mot de passe admin → ⚙ → saisir l'adresse IP de l'imprimante →
   « Tester la connexion » → « Enregistrer ».

Le scanner est trouvé automatiquement à `https://<IP de l’imprimante>/eSCL` ; « Tester le scanner »
dans la page admin le confirme (sinon saisir son adresse).

Mise à jour : [`deploy/update-and-restart.sh`](deploy/update-and-restart.sh) (pull de `main`, reconstruction,
redémarrage, attente de l'état *healthy*). Arrêt : `docker compose down`. La configuration est conservée
dans le volume `ape-data` ; les fichiers temporaires (PDF déposés, pages numérisées) vont dans `ape-spool`,
purgé au démarrage.

L'imprimante doit avoir une adresse IP fixe (réservation DHCP) et IPP activé
(c'est le cas par défaut sur l'ET-3956).

## Développement

Tests (MuPDF installé pour couvrir la conversion PDF → PWG-raster) :

```bash
docker run --rm -v "$PWD":/src -w /src golang:1.25-alpine sh -c 'apk add -q mupdf-tools && go test ./...'
```

En local, sans TLS : `APE_DEV_INSECURE_COOKIE=1` (cookie sans `Secure`) ; ne jamais l'utiliser
en production.
