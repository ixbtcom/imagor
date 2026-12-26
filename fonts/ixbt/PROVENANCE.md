# Provenance of bundled ixbt fonts

Source repository: `web/ixbtwire/resources/fonts/` (decompressed from project WOFF2 assets; no font design changes).
License: **SIL Open Font License 1.1** — full license text and copyright notices for all three families are in [`text-preview-fonts-OFL.txt`](text-preview-fonts-OFL.txt).

| File | Bytes | SHA-256 | Version (`name` ID 5) | Glyphs (`maxp`) | Fontconfig `langs` | `lang=ru` | Source WOFF2 in `ixbtwire` |
|---|---|---|---|---|---|---|---|
| `text-preview-montserrat-bold.ttf` | 278 680 | `0632d786804eeaa5ae1267fe8a0741e9eee090482ed9724553e60710e84fb2e1` | `Version 7.222` | 1961 | 170 | yes | `public/vendor/fonts/montserrat/Montserrat-Bold.woff2` |
| `text-preview-montserrat-semibold.ttf` | 277 652 | `c3585a611133e071082b2f9931696aa83acf8ce735f863c537ac15b0aa704de7` | `Version 7.222` | 1961 | 170 | yes | `public/vendor/fonts/montserrat/Montserrat-SemiBold.woff2` |
| `text-preview-inter-regular.ttf` | 320 396 | `2aa0bb37ef4f4bedf8f804dfc06d1d09b7e6db0f124e7e797bf7bb54f2b81747` | `Version 4.000;git-a52131595` | 2926 | 185 | yes | `public/vendor/fonts/inter/Inter-Regular.woff2` |
| `text-preview-inter-semibold.ttf` | 324 848 | `4d9f7d87d1eebcfad9a09d336c52eeb64d3b98b1d49447fa285eef5e1b8882c6` | `Version 4.000;git-a52131595` | 2926 | 185 | yes | `public/vendor/fonts/inter/Inter-SemiBold.woff2` |
| `text-preview-jetbrains-mono-semibold.ttf` | 64 608 | `3fd89551783d218791dfe7a7b991301a883ae63c2bd66b4ceb5d1eeb682807f5` | `Version 2.211` | 490 | 92 | yes | `resources/fonts/jetbrains-mono-v23-cyrillic_latin-600.woff2` |

## Subsetting and Cyrillic coverage

- `text-preview-jetbrains-mono-semibold.ttf` is smaller (64 608 B, 490 glyphs) because it comes from a Cyrillic+Latin subset WOFF2 (`jetbrains-mono-v23-cyrillic_latin-600.woff2`).
- Checked via `fc-query --format='%{lang}'` and TTF `cmap` inspection: all five TTF files report `ru` and contain 100% of the Russian alphabet (`А-Я`, `а-я`, `Ё`, `ё`) plus `«`, `»`, `—`, `–`, `№` (zero missing characters).
