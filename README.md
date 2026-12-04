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

1. Définir **`APE_USER_PASSWORD` et `APE_ADMIN_PASSWORD`** dans `docker-compose.yml`, ou mieux dans un
   fichier `.env` à côté (ignoré par git, le dépôt étant public)
   (12 caractères min., différents), ajuster `APE_TRUSTED_PROXIES` à l'adresse de nginx.
2. `docker compose up -d --build`
3. Se connecter avec le mot de passe admin → ⚙ → saisir l'adresse IP de l'imprimante →
   « Tester la connexion » → « Enregistrer ».

Le scanner est trouvé automatiquement à `https://<IP de l’imprimante>/eSCL` ; « Tester le scanner »
dans la page admin le confirme (sinon saisir son adresse).

Arrêt : `docker compose down`. La configuration est conservée dans le volume `ape-data` ;
les fichiers temporaires (PDF déposés, pages numérisées) vont dans `ape-spool`, purgé au démarrage.

### Exemple nginx

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto https;
    client_max_body_size 210m;      # 10 fichiers × 20 Mo
    proxy_request_buffering off;
    add_header Strict-Transport-Security "max-age=31536000" always;
}
```

L'imprimante doit avoir une adresse IP fixe (réservation DHCP) et IPP activé
(c'est le cas par défaut sur l'ET-3956).

## Développement

Tests (MuPDF installé pour couvrir la conversion PDF → PWG-raster) :

```bash
docker run --rm -v "$PWD":/src -w /src golang:1.25-alpine sh -c 'apk add -q mupdf-tools && go test ./...'
```

En local, sans TLS : `APE_DEV_INSECURE_COOKIE=1` (cookie sans `Secure`) ; ne jamais l'utiliser
en production.
