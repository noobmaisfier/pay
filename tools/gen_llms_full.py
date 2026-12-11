#!/usr/bin/env python3
"""Génère llms-full.txt (et llms.txt) à partir du code, pour qu'ils ne dérivent pas de la réalité.

  python3 tools/gen_llms_full.py            # écrit llms-full.txt et llms.txt à la racine du dépôt

Entrées :
  tools/llms_template.md   narration éditable, avec des marqueurs {{...}} remplacés par :
    {{godoc:ID}}           `go doc -all` d'un package (ID : core, billing, marketplace, payhttp, wave, paydunya, stripe, adyen)
    {{snippet:NOM}}        bloc entre "// BEGIN NOM" et "// END NOM" dans examples/workflows/*.go,
                           providers/*/example_test.go ou client-ts/examples/* (ces fichiers sont COMPILÉS)
    {{dts:NOM}}            client-ts/dist/src/NOM.d.ts (généré par `npm run build`)
    {{file:CHEMIN|LANG}}   fichier du dépôt, tel quel
    {{toc}}                table des matières (titres de niveau 2 du modèle)

Prérequis : go, node/npm (pour les .d.ts). Pour les modules providers/stripe et providers/adyen,
lance `go mod tidy` une fois (le script appelle `go doc` dans chaque module).
Échoue bruyamment si un marqueur est inconnu, si un extrait manque ou si les blocs de code sont déséquilibrés.
"""
import os
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
GODOC = {
    "core": ".",
    "billing": "billing",
    "marketplace": "marketplace",
    "payhttp": "payhttp",
    "wave": "providers/wave",
    "paydunya": "providers/paydunya",
    "stripe": "providers/stripe",
    "adyen": "providers/adyen",
}
GODOC_PKG = ["pay", "billing", "marketplace", "payhttp", "wave", "paydunya", "stripe", "adyen"]
SNIPPET_GLOBS = ["examples/workflows/*.go", "providers/*/example_test.go", "client-ts/examples/*.ts", "client-ts/examples/*.tsx"]
LANG = {".go": "go", ".ts": "ts", ".tsx": "tsx", ".sql": "sql", ".json": "json", ".md": "markdown"}


def fail(msg: str) -> None:
    sys.exit(f"gen_llms_full: {msg}")


def run(cmd, cwd):
    r = subprocess.run(cmd, cwd=cwd, capture_output=True, text=True, env=os.environ)
    if r.returncode != 0:
        fail(f"`{' '.join(cmd)}` a échoué dans {cwd}:\n{r.stderr.strip()}")
    return r.stdout


def fence(body: str, lang: str) -> str:
    body = body.rstrip("\n")
    if "```" in body:
        fail("un extrait contient déjà ``` : impossible de l'insérer dans un bloc de code")
    return f"```{lang}\n{body}\n```"


def godoc(pkg_id: str) -> str:
    if pkg_id not in GODOC:
        fail(f"godoc inconnu : {pkg_id}")
    out = run(["go", "doc", "-all", "."], ROOT / GODOC[pkg_id])
    return fence("\n".join(line.rstrip() for line in out.splitlines()), "text")


_snippets = None


def snippets() -> dict:
    global _snippets
    if _snippets is None:
        _snippets = {}
        for pattern in SNIPPET_GLOBS:
            for path in sorted(ROOT.glob(pattern)):
                text = path.read_text(encoding="utf-8")
                for m in re.finditer(r"^[ \t]*// BEGIN (\w+)[ \t]*\n(.*?)^[ \t]*// END \1[ \t]*$", text, re.S | re.M):
                    name = m.group(1)
                    if name in _snippets:
                        fail(f"extrait en double : {name}")
                    _snippets[name] = (m.group(2), LANG[path.suffix])
    return _snippets


def snippet(name: str) -> str:
    s = snippets()
    if name not in s:
        fail(f"extrait introuvable : {name} (connus : {', '.join(sorted(s))})")
    body, lang = s[name]
    # la doc montre le nom du paquet publié, pas le chemin relatif des exemples
    body = body.replace('"../src/index.js"', '"@noobmaisfier/pay-client"').replace('"../src/react.js"', '"@noobmaisfier/pay-client/react"')
    return fence(body, lang)


def dts(name: str) -> str:
    p = ROOT / "client-ts" / "dist" / "src" / f"{name}.d.ts"
    if not p.exists():
        run(["npm", "run", "build"], ROOT / "client-ts")
    if not p.exists():
        fail(f"{p} introuvable : lance `npm install && npm run build` dans client-ts/")
    body = re.sub(r"^//# sourceMappingURL=.*$", "", p.read_text(encoding="utf-8"), flags=re.M)
    return fence(body, "ts")


def file(spec: str) -> str:
    path, _, lang = spec.partition("|")
    p = ROOT / path
    if not p.exists():
        fail(f"fichier introuvable : {path}")
    return fence(p.read_text(encoding="utf-8"), lang or LANG.get(p.suffix, "text"))


def toc(template: str) -> str:
    lines = []
    in_code = False
    for line in template.splitlines():
        if line.startswith("```"):
            in_code = not in_code
        elif not in_code and line.startswith("## ") and line[3:].strip() != "Table des matières":
            lines.append(f"- {line[3:].strip()}")
    return "\n".join(lines)


def expand(template: str) -> str:
    def repl(m):
        kind, _, arg = m.group(1).partition(":")
        if kind == "godoc":
            return godoc(arg)
        if kind == "snippet":
            return snippet(arg)
        if kind == "dts":
            return dts(arg)
        if kind == "file":
            return file(arg)
        if kind == "toc":
            return toc(template)
        fail(f"marqueur inconnu : {{{{{m.group(1)}}}}}")

    return re.sub(r"\{\{([^{}]+)\}\}", repl, template)


def check_identifiers(out: str) -> None:
    """Refuse de produire une doc qui cite une API inexistante : chaque `pkg.Ident` de la narration
    doit figurer dans le `go doc` de ce package, et chaque méthode/constante citée dans l'API Go ou TypeScript."""
    start = out.index("## 15. Annexes")
    after = re.search(r"^## (?!15\.)", out[start + 5 :], re.M)  # section suivante : le glossaire est de la narration aussi
    end = start + 5 + after.start() if after else len(out)
    narr, annex = out[:start] + out[end:], out[start:end]
    pos = {}
    for pkg in GODOC_PKG:
        m = re.search(rf"^package {pkg} // import", annex, re.M)
        if not m:
            fail(f"annexe go doc introuvable pour le package {pkg}")
        pos[pkg] = m.start()
    order = sorted(pos.items(), key=lambda kv: kv[1])
    end_go = annex.index("### B.")
    docs = {pkg: annex[i : (order[k + 1][1] if k + 1 < len(order) else end_go)] for k, (pkg, i) in enumerate(order)}
    everything = " ".join(docs.values()) + annex[end_go : annex.index("### C.")]

    def word(ident: str, text: str) -> bool:
        return re.search(rf"\b{re.escape(ident)}\b", text) is not None

    missing = set()
    for m in re.finditer(r"\b(" + "|".join(GODOC_PKG) + r")\.([A-Z]\w+)", narr):
        if not word(m.group(2), docs[m.group(1)]):
            missing.add(f"{m.group(1)}.{m.group(2)}")
    for name in set(re.findall(r"`(?:\w+\.)?([A-Z][A-Za-z]+)\(", narr)):
        if not word(name, everything):
            missing.add(f"{name}()")
    for name in set(re.findall(r"`((?:Err|Event|Status|Action|Verdict|Mode|Timing|Fee|Dispute|Payout)[A-Z]\w+)`", narr)):
        if not word(name, everything):
            missing.add(name)
    if missing:
        fail("identifiants cités dans la narration mais absents de l'API générée : " + ", ".join(sorted(missing)))


def check(out: str) -> None:
    fences = sum(1 for l in out.splitlines() if l.startswith("```"))
    if fences % 2:
        fail(f"blocs de code déséquilibrés ({fences} délimiteurs)")
    for bad in ("TODO", "FIXME", "XXX"):
        if re.search(rf"\b{bad}\b", out):
            fail(f"{bad} trouvé dans la sortie")
    if "{{" in out:
        fail("marqueur {{...}} non remplacé")
    check_identifiers(out)


LLMS_TXT = """# pay

> Lib Go de paiement pour SaaS et marketplaces (Wave, PayDunya, Stripe, Adyen) : cœur sans dépendance, commissions et grand livre purs, abonnements avec prorata, client TypeScript. Elle ne touche jamais à ta base de données.

La documentation complète, générée depuis le code (signatures Go et TypeScript, extraits compilés, SQL, contrat JSON), est dans un seul fichier : llms-full.txt. Lis d'abord sa section « Règles à suivre » avant d'écrire du code.

## Documentation

- [llms-full.txt](llms-full.txt): documentation complète en un fichier (concepts, providers, marketplace, billing, client TypeScript, workflows, SQL, dépannage, API)
- [README.md](README.md): présentation et démarrage rapide

## Code

- [pay.go](pay.go): types du cœur (Money, Payment, Event, statuts, erreurs)
- [provider.go](provider.go): interfaces de capacités (Provider, Refunder, Capturer, Payouter...)
- [router.go](router.go): routage par règles avec fallback
- [webhook.go](webhook.go): WebhookHandler générique
- [marketplace/](marketplace/): commissions, split natif ou reversement, grand livre, réconciliation
- [billing/](billing/): abonnements, relances, changement de plan avec prorata
- [payhttp/](payhttp/): handlers HTTP pour le client TypeScript
- [client-ts/](client-ts/): client TypeScript et hooks React
- [providers/](providers/): adapters Wave, PayDunya, Stripe, Adyen

## Données

- [migrations/](migrations/): schéma SQL à copier dans tes migrations
- [contract/](contract/): fixtures JSON partagées par les tests Go et TypeScript

## Optional

- [examples/](examples/): exemples d'intégration exécutables
"""


def main() -> None:
    template = (ROOT / "tools" / "llms_template.md").read_text(encoding="utf-8")
    out = expand(template)
    check(out)
    (ROOT / "llms-full.txt").write_text(out.rstrip("\n") + "\n", encoding="utf-8")
    (ROOT / "llms.txt").write_text(LLMS_TXT, encoding="utf-8")
    n = out.count("\n") + 1
    print(f"llms-full.txt : {n} lignes, {len(out.encode()) // 1024} Kio ; llms.txt écrit")


if __name__ == "__main__":
    main()
