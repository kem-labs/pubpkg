# Customizing the web interface

There are three levels, from least to most work: settings for the name, logo and colours; replacement files such as a stylesheet; and replacement page templates. All of them are read when the server starts, and a mistake in any of them stops the server from starting with a message that names the problem, so a broken page is never served.

## Name, logo and colours

```yaml
ui:
  title: Acme Packages
  tagline: Everything the mobile teams ship.
  logo: /etc/pubpkg/acme.svg
  colors:
    primary: "#b4005a"
    primary_dark: "#ff7ab8"
    header: "#1a1024"
    banner: "#120a1a"
    footer: "#1a1024"
```

| Setting | Environment variable | What it changes |
| --- | --- | --- |
| `ui.title` | `PUBPKG_UI_TITLE` | The name in the header, the start page and browser tabs |
| `ui.tagline` | `PUBPKG_UI_TAGLINE` | The sentence under the search box of the start page |
| `ui.logo` | `PUBPKG_UI_LOGO` | An `.svg`, `.png`, `.jpg` or `.webp` file shown in place of the built-in mark and the title. It is drawn 30 pixels high in the header |
| `ui.colors.primary` | `PUBPKG_UI_COLORS_PRIMARY` | Links and buttons in the light theme |
| `ui.colors.primary_dark` | `PUBPKG_UI_COLORS_PRIMARY_DARK` | Links in the dark theme and on the dark header |
| `ui.colors.header` | `PUBPKG_UI_COLORS_HEADER` | The bar at the top |
| `ui.colors.banner` | `PUBPKG_UI_COLORS_BANNER` | The band that holds the search box |
| `ui.colors.footer` | `PUBPKG_UI_COLORS_FOOTER` | The footer |

Colours are hex values: `#rgb` or `#rrggbb`. The header, banner and footer carry white text, so keep them dark.

## Replacing files

```yaml
ui:
  static_dir: /etc/pubpkg/static
```

A file in this directory is served at `/static/<name>`, in place of the built-in file of that name if there is one. The built-in files are:

| File | What it is |
| --- | --- |
| `pubpkg.css` | The stylesheet. Colours and sizes are custom properties at the top of the file |
| `pubpkg.js` | Copy buttons, the theme switch and the filter button on small screens. The pages work without it |
| `theme.js` | Applies the saved light or dark choice before the page is drawn |
| `search.svg` | The magnifying glass in the header |

To restyle beyond the colour settings without maintaining a copy of the whole stylesheet, add your own file and load it from a replacement `layout.html` (below), after `pubpkg.css`.

Pages are sent with a content security policy that only allows scripts and styles from the server itself. Inline `<script>` and `<style>` elements and `style="..."` attributes in a template will not take effect; put the code in a file in `static_dir`.

## Replacing templates

```yaml
ui:
  templates_dir: /etc/pubpkg/templates
```

A file in this directory replaces the built-in template of the same name. The templates are Go [`html/template`](https://pkg.go.dev/html/template) files:

| File | Page |
| --- | --- |
| `layout.html` | The frame around every page: head, header, search band, footer |
| `partials.html` | Pieces shared between pages: the logo, icons, the entry of a package in a list |
| `home.html` | Start page |
| `packages.html` | Package list and search results |
| `package.html` | Package page, with all its tabs |
| `help.html` | Help |
| `login.html`, `account.html` | Sign-in and a person's own tokens |
| `admin.html` | Administration pages |
| `error.html` | "Not found" and other errors |

Start from the built-in file: they are in [`internal/web/templates`](../internal/web/templates) in the source of the version you run. Each page file defines a template named `main`, which `layout.html` places in the frame; `layout.html` defines `layout`.

The simplest useful replacement is the help page, to say who to ask and which naming rules apply:

```html
{{define "main"}}
<div class="container content-page">
  <h1 class="page-title">Help</h1>
  <p>Packages here are named <code>acme_*</code>. Ask in #mobile-platform for publish access.</p>
</div>
{{end}}
```

Things to know before replacing the larger templates:

- **Addresses.** Start every link to the server with `{{.Base}}`, as the built-in templates do, or pages break behind a reverse proxy with a path.
- **Forms.** Every form that posts needs the hidden `csrf` field the built-in forms carry.
- **Upgrades.** The values a template receives are not a stable interface yet and can change between releases before 1.0. A replacement that names a value which no longer exists stops the server at start, so the problem shows during the upgrade and not on a page. Keep replacements small, and compare them with the built-in files when upgrading.

The `pubpkg_session` cookie, the security headers and the access checks are not part of the templates and cannot be changed by them.
