# APE Saint-Agathon — Service d'impression web

## 1. Contexte et objectif

L'Association des Parents d'Élèves (APE) des écoles maternelle et élémentaire de
Saint-Agathon dispose d'une imprimante **Epson EcoTank ET-3956** connectée au LAN.
Le service fournit une page web permettant aux membres de l'APE d'imprimer des PDF
sur cette imprimante depuis un smartphone, une tablette ou un ordinateur, y compris
à distance (le service est exposé sur Internet via un reverse-proxy nginx qui
fournit le TLS).

## 2. Utilisateurs et rôles

| Rôle | Authentification | Droits |
|---|---|---|
| **Membre** | mot de passe « membre » partagé | voir l'état de l'imprimante et l'encre, déposer des PDF, choisir les options, lancer des impressions, voir les derniers travaux |
| **Administrateur** | mot de passe « admin » partagé | tout ce que fait un membre + page de configuration (liaison de l'imprimante, options par défaut, limites) |

Les deux mots de passe sont fournis par variables d'environnement dans le
`docker-compose.yml`. Il n'y a pas de comptes nominatifs.

## 3. Exigences fonctionnelles

### 3.1 Connexion
- F-1 Écran de connexion avec un unique champ mot de passe ; le rôle est déduit du mot de passe saisi.
- F-2 Session valable 12 h (configurable), renouvelée à l'usage ; bouton « Se déconnecter ».
- F-3 Message d'erreur générique (« Mot de passe incorrect »), sans indication du rôle.

### 3.2 État de l'imprimante
- F-10 Affichage permanent : modèle, état synthétique (**Prête**, **Impression en cours**, **Attention**, **Erreur**, **Hors ligne**, **Non configurée**) avec voyant couleur, et détail lisible (bourrage, plus de papier, capot ouvert…) traduit en français à partir de `printer-state-reasons`.
- F-11 Niveaux d'encre des 4 réservoirs (Noir, Cyan, Magenta, Jaune) en jauges verticales avec pourcentage ; alerte visuelle sous 20 % (seuil configurable) et bandeau d'avertissement.
- F-12 Rafraîchissement automatique (toutes les 5 s côté navigateur, l'interrogation de l'imprimante étant mise en cache côté serveur ~5 s).

### 3.3 Dépôt de documents
- F-20 Zone de glisser-déposer (grand écran) + bouton « Choisir des PDF » (tous écrans).
- F-21 PDF uniquement (vérification du type et de la signature `%PDF-` côté serveur) ; taille max par fichier configurable (défaut 20 Mo) ; 10 fichiers max par lot.
- F-22 Liste des fichiers déposés avec nom, nombre de pages estimé, bouton de retrait.
- F-23 Les fichiers sont stockés temporairement (volume de spool sur disque, purgé au démarrage) et supprimés après impression, au retrait, à la déconnexion, ou au plus tard 30 min après dépôt.

### 3.4 Options d'impression
- F-30 Copies (1 à 20, limite configurable).
- F-31 Couleur / Noir & blanc.
- F-32 Recto-verso : Non / Bord long / Bord court.
- F-33 Pages : toutes, ou plage (« 1-3,5 »).
- F-34 Qualité : Éco / Normale / Haute.
- F-35 Orientation : Auto / Portrait / Paysage.
- F-36 Les options proposées sont filtrées selon les capacités annoncées par l'imprimante (ex. recto-verso masqué s'il n'est pas supporté).
- F-37 Le bouton « Imprimer » récapitule le nombre de documents et de feuilles estimé.
- F-38 Une limite de pages par lot (défaut 100, configurable par l'admin) protège le stock de papier et d'encre.

### 3.5 Suivi des travaux
- F-40 Liste des 10 derniers travaux (tous membres confondus) : nom, état (En attente, Impression x/y, Terminé, Annulé, Erreur), heure.
- F-41 Un travail en attente ou en cours peut être annulé (membre : ses propres travaux de la session ; admin : tous).

### 3.6 Numérisation (scanner de l'ET-3956)
L'ET-3956 dispose d'une vitre et d'un chargeur automatique (ADF) de 30 feuilles, potentiellement recto-verso.
- F-60 Onglet « Numériser » à côté de « Imprimer », pour membres et admin.
- F-61 État du scanner (Prêt, Numérisation en cours, Chargeur vide, Bourrage chargeur, Capot ouvert, Hors ligne…) et état du chargeur (chargé / vide).
- F-62 Options : source **Chargeur** / **Vitre** (chargeur proposé par défaut s'il contient du papier) ; **recto-verso** (uniquement si le chargeur l'annonce) ; **Couleur** / **Niveaux de gris** ; **résolution** 150 / 300 / 600 ppp (filtrée par les capacités et le maximum admin). Défaut : 300 ppp, niveaux de gris.
- F-63 Chargeur : un clic numérise tout le paquet ; progression page par page ; bouton « Annuler ». En recto-verso, les versos que le scanner renvoie retournés (ET-3956) sont remis à l'endroit sans ré-encodage (`APE_SCAN_BACK_ROTATE`, défaut 180).
- F-64 Vitre : « Numériser la page » ajoute une page au document en cours (« Ajouter une page »).
- F-65 Document en cours : vignettes des pages, suppression d'une page, « Tout effacer ».
- F-66 Récupération : **Télécharger en PDF** (pages assemblées en un seul PDF) ou **JPEG** (image seule, ou ZIP si plusieurs pages).
- F-67 **Photocopier** : impression directe du document numérisé avec copies, couleur, recto-verso ; soumis à la limite de pages par impression.
- F-68 Un seul scan à la fois (verrou global) ; un membre voit « Scanner occupé » si un autre numérise. Annulation par son auteur ou l'admin.
- F-69 Les pages numérisées sont propres à la session, supprimées à la déconnexion, à l'expiration de session ou au plus tard 30 min après la dernière page.
- F-70 Limites admin : activation de la fonction, pages max par document (défaut 50), résolution max (défaut 600 ppp).

### 3.7 Configuration (admin)
- F-80 Saisie de l'adresse de l'imprimante (IP ou nom, ou URI `ipp://…`) ; bouton « Tester la connexion » qui affiche modèle, firmware et capacités détectées (formats, recto-verso, couleur, formats papier).
- F-81 Bouton « Imprimer une page de test ».
- F-82 Options par défaut (couleur, recto-verso, qualité) et limites (pages max par lot, copies max, seuil d'alerte encre).
- F-83 Adresse du scanner eSCL : déduite de l'imprimante (`https://<hôte>/eSCL`) ou saisie ; bouton « Tester le scanner ».
- F-84 La configuration est persistée dans un volume (`/data/config.json`).
- F-85 *(phase 2)* Découverte automatique de l'imprimante sur le réseau (mDNS/DNS-SD `_ipp._tcp`), qui nécessite `network_mode: host`.

## 4. Interface (charte validée : maquette C)

- Thème sombre contrasté (fond `#14181f`, cartes `#1c212b`), accents tirés du logo :
  vert `#4cc72a`, rose `#ee5fa0`, bleu `#2bb0d8`, orange `#f7a829`.
- Logo APE affiché sur fond blanc arrondi dans l'en-tête et l'écran de connexion.
- Icônes vectorielles au trait (SVG intégrés), pas d'emoji.
- **Responsive** :
  - Onglets « Imprimer » / « Numériser » en tête de la zone principale.
  - < 560 px : une colonne ; ordre état/encre → documents → options → derniers travaux ; bouton « Imprimer » collé en bas d'écran ; options une par ligne.
  - ≥ 560 px : options sur 2 colonnes.
  - ≥ 860 px : colonne gauche (état, encre, travaux) + colonne droite (documents, options) ; glisser-déposer.
  - ≥ 1200 px : options sur 3 colonnes.
  - ≥ 2000 px / ≥ 3000 px : mise à l'échelle globale ×1,35 / ×2,2 (écrans 2K/4K).
- Aucune ressource externe (polices, CDN) : tout est servi par le service.
- Langue : français.

## 5. Exigences techniques

### 5.1 Architecture
```
Navigateur ──HTTPS──> nginx (TLS, existant) ──HTTP──> ape-print (Go, :8080) ──IPP/HTTP :631──> Epson ET-3956
```
- T-1 **Backend en Go** (bibliothèque standard uniquement, aucune dépendance Go tierce), binaire unique, front embarqué (`embed`). Seule dépendance système : **MuPDF** (`mutool`) pour le rendu des PDF (T-4).
- T-2 **Front** HTML/CSS/JS sans framework ni étape de build.
- T-3 Communication avec l'imprimante en **IPP natif** (IPP Everywhere / AirPrint) : `Get-Printer-Attributes`, `Print-Job`, `Get-Job-Attributes`, `Cancel-Job`. Pas de CUPS.
- T-3b Numérisation en **eSCL** (AirScan : HTTP + XML, `ScannerCapabilities`, `ScannerStatus`, `ScanJobs`, `NextDocument`). Pages demandées en JPEG, assemblées en PDF par le service (flux, sans décodage d'image → mémoire constante).
- T-3c IPP sur **TLS** : l'ET-3956 répond « 426 Upgrade Required » en HTTP clair ; le client bascule automatiquement en HTTPS (`ipps`) et le mémorise.
- T-4 Si l'imprimante accepte `application/pdf`, le PDF est envoyé tel quel. Sinon (cas de l'ET-3956 : PWG-raster, URF, JPEG, ESC/P-R uniquement), le service **convertit le PDF en PWG-raster** : rendu page par page par `mutool draw` (300 ppp, gris ou sRGB), encodage PWG en Go (en flux, une page en mémoire). Le service applique lui-même :
  - la **sélection de pages** (`page-ranges` non supporté par l'imprimante) ;
  - les **copies** (`copies-supported = 1-1` en PWG-raster), avec une page blanche entre deux exemplaires en recto-verso si le nombre de pages est impair ;
  - la **rotation des versos** selon `pwg-raster-document-sheet-back` (ET-3956 : `rotated` → verso tourné de 180° en bord long) — surchargeable par `APE_SHEET_BACK` ;
    - la **rotation automatique** des pages paysage et l'ajustement des formats non A4 dans la zone imprimable ;
  - la **compression gzip** du raster si l'imprimante l'annonce (`compression-supported`), avec repli automatique sans compression en cas de refus.
- T-5 Empreinte cible : image Docker ~80 Mo (dont MuPDF ~50 Mo), RAM ~5 Mo au repos, ~40 Mo pendant une conversion (limite conteneur 192 Mo).
- T-6 Aucune base de données : configuration en JSON sur volume, sessions et historique en mémoire (perdus au redémarrage, acceptable).

### 5.2 Déploiement
- T-10 `docker-compose.yml` : un service `ape-print`, variables `APE_USER_PASSWORD`, `APE_ADMIN_PASSWORD`, volume `/data`, volume `/spool` pour les fichiers temporaires (sur disque : un tmpfs serait compté dans la limite mémoire du conteneur).
- T-11 Image Alpine minimale (MuPDF seul paquet ajouté), utilisateur non-root (UID 65532), système de fichiers en lecture seule, `cap_drop: ALL`, `no-new-privileges`, limites mémoire/CPU/pids.
- T-12 Healthcheck HTTP (`/healthz`).
- T-13 Le service écoute en HTTP sur le réseau interne, derrière nginx (qui ajoute HSTS et le TLS).

## 6. Exigences de sécurité (service exposé publiquement)

### Authentification et sessions
- S-1 Mots de passe lus depuis l'environnement ; refus de démarrer s'ils sont absents, identiques, ou trop courts (8 caractères min. pour APE_USER_PASSWORD, 12 pour APE_ADMIN_PASSWORD).
- S-2 Comparaison en temps constant (sur empreintes SHA-256).
- S-3 Jeton de session aléatoire 256 bits (crypto/rand), stocké côté serveur ; cookie `__Host-ape_session` : `HttpOnly`, `Secure`, `SameSite=Strict`, `Path=/`.
- S-4 Expiration absolue (12 h) et d'inactivité (2 h) ; invalidation à la déconnexion ; nombre de sessions simultanées borné.
- S-5 Anti-force-brute : par IP, 5 échecs → blocage progressif (jusqu'à 15 min) ; limite globale d'échecs/minute ; délai fixe sur chaque échec.
- S-6 IP cliente prise dans `X-Forwarded-For`/`X-Real-IP` **uniquement** si la requête provient d'un proxy de confiance (`APE_TRUSTED_PROXIES`, CIDR).

### Requêtes
- S-10 Protection CSRF : jeton par session exigé en en-tête `X-CSRF-Token` sur toute requête modifiante, en plus de `SameSite=Strict` et d'un contrôle `Sec-Fetch-Site`/`Origin`.
- S-11 Autorisation vérifiée côté serveur sur chaque route (`/api/admin/*` réservé admin).
- S-12 Taille de requête bornée (`http.MaxBytesReader`), timeouts serveur (lecture, écriture, inactivité, en-têtes).
- S-13 Validation stricte de toutes les options (listes blanches, bornes numériques, syntaxe de plage de pages).
- S-14 Fichiers : signature `%PDF-` vérifiée, nom d'origine assaini (affichage uniquement, jamais utilisé comme chemin), stockage sous un identifiant aléatoire, isolés par session, quota par session.

### Imprimante / SSRF
- S-20 L'adresse de l'imprimante n'est modifiable que par l'admin ; elle doit se résoudre vers une adresse **privée** (RFC 1918, ULA, link-local) — loopback et adresses publiques refusées sauf option explicite de développement.
- S-20b Même règle pour l'adresse du scanner eSCL.
- S-21 Schémas autorisés : `ipp`, `ipps`, `http`, `https` ; aucune redirection suivie ; timeouts courts ; réponses IPP bornées en taille.

### En-têtes et front
- S-30 `Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'`.
- S-31 `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`, `Permissions-Policy` restrictive, `Cross-Origin-Opener-Policy: same-origin`.
- S-32 Aucun script inline ; aucun `innerHTML` avec des données utilisateur (noms de fichiers insérés via `textContent`).
- S-33 Messages d'erreur génériques côté client, détails seulement dans les logs.

### Exploitation
- S-40 Logs structurés (connexions réussies/échouées avec IP, impressions avec rôle, nb pages) sans mots de passe ni contenu de document.
- S-41 Audit avant mise en production : `go vet`, `govulncheck`, `staticcheck`, revue de code sécurité, scan de l’image (Trivy). MuPDF traite des PDF non fiables : processus séparé par page, délai max, sous l’utilisateur non-root, conteneur en lecture seule et limité en mémoire ; suivre les mises à jour de sécurité du paquet `mupdf-tools`.

## 7. Environnement de développement

- Le développement initial s'est appuyé sur un simulateur IPP/eSCL de l'ET-3956, retiré avant publication ; la validation finale a été faite sur l'imprimante réelle (voir `docs/ET-3956.md`).
- Tests unitaires : encodage IPP, eSCL, assemblage PDF, encodage PWG-raster et conversion avec MuPDF.

## 8. Hors périmètre (v1)

- Comptes nominatifs, quotas par personne, comptabilité.
- Formats autres que PDF (images, Word…).
- Notifications (e-mail quand l'encre est basse).
