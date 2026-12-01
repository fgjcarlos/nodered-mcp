# nodered-mcp

[English](README.md) | **Español**

Un servidor [MCP (Model Context Protocol)](https://modelcontextprotocol.io)
escrito en Go que expone la admin API de Node-RED a clientes de IA
como tools, resources y prompts.

```mermaid
flowchart LR
  client["Cliente MCP<br/>(Claude, Cursor, …)"]
  server["nodered-mcp<br/>(este binario)"]
  nr["Node-RED :1880"]
  client -- "stdio / HTTP" --> server
  server -- "HTTP" --> nr
```

`nodered-mcp` es independiente del proveedor. El mismo binario
funciona con cualquier cliente compatible con MCP — Claude Desktop,
Claude Code, Cursor, VS Code, Gemini CLI, OpenCode, Pi, Cline — sea
cual sea el modelo subyacente.

## Contenido

- [Instalación](#instalación)
- [Docker](#docker)
- [Límite de solicitudes HTTP](#límite-de-solicitudes-http)
- [Documentación](#documentación)
- [Seguridad](#seguridad)
- [Desarrollo](#desarrollo)
- [Licencia](#licencia)

¿Nuevo en MCP o Node-RED? Empieza por la
[guía de inicio](./docs/es/getting-started.md).

## Instalación

Tres canales admitidos. Elige el que mejor te encaje:

### Plataformas compatibles (canal npm)

El paquete npm publica binarios nativos precompilados para todas
las plataformas de escritorio comunes vía `optionalDependencies`.
npm resuelve el correcto para tu máquina en el momento de
instalación — no tienes que elegir nada:

| OS      | Arquitecturas                            | Paquete npm                                       |
| ------- | ---------------------------------------- | ------------------------------------------------- |
| Linux   | x64, ARM64 (Raspberry Pi, AWS Graviton)  | `@fgjcarlos/nodered-mcp-linux-{x64,arm64}`        |
| macOS   | x64 (Intel), ARM64 (Apple Silicon M1/M2/M3/M4) | `@fgjcarlos/nodered-mcp-darwin-{x64,arm64}` |
| Windows | x64, ARM64 (Snapdragon X / Surface Pro X) | `@fgjcarlos/nodered-mcp-win32-{x64,arm64}`       |

Los seis paquetes `@fgjcarlos/nodered-mcp-<plat>-<arch>` son
paquetes internos de plataforma — instalas el principal
`@fgjcarlos/nodered-mcp` y npm descarga el que corresponda. Cada
uno declara un filtro `os`/`cpu` para que npm solo descargue el binario
que coincide con tu máquina. Para arquitecturas no admitidas
(p. ej. Linux PowerPC, FreeBSD), usa `go install` o Docker.

```bash
# npm — Linux, macOS y Windows en amd64/arm64. Recomendado.
npm install -g @fgjcarlos/nodered-mcp
```

```bash
# go install — para quien tenga toolchain de Go.
go install github.com/fgjcarlos/nodered-mcp/cmd/nodered-mcp@latest
```

```bash
# Docker — descarga la imagen y sigue el ejemplo completo de arranque de abajo.
docker pull ghcr.io/fgjcarlos/nodered-mcp:latest
```

El canal de npm publica binarios nativos por plataforma usando el
mecanismo `optionalDependencies` del registro. Al ejecutar `npm install
-g @fgjcarlos/nodered-mcp`, npm resuelve uno de los seis paquetes
de plataforma con scope (`@fgjcarlos/nodered-mcp-<plat>-<arch>`)
filtrando por `os`/`cpu`, y el wrapper en `bin/nodered-mcp.js`
vuelve a ejecutar el ejecutable correspondiente. No se ejecutan scripts
de lifecycle durante la instalación — `npm install -g --ignore-scripts
@fgjcarlos/nodered-mcp` funciona en entornos que desactivan
postinstall. La integridad del registro reemplaza al verificador de
checksum que descargaba desde GitHub.

La GitHub Release sigue publicando los mismos seis archivos `.tar.gz`
para descargas directas (consumidores tipo `go install` o cachés
de CI), pero el canal de npm ya no los descarga en tiempo de
instalación.

Tras instalar, genera el snippet para tu cliente MCP:

```bash
# 2. Generar el snippet para tu cliente MCP
nodered-mcp init --write

# 3. Reinicia tu cliente MCP; aparecen 44 tools bajo el servidor "nodered"
```

¿Problemas? Consulta [`docs/es/troubleshooting.md`](./docs/es/troubleshooting.md).

## Docker

La imagen sirve HTTP streamable en el puerto `8090`. No contiene un token
MCP ni una URL de Node-RED: un token no se puede incluir de forma segura en
una imagen y `host.docker.internal` no está disponible en todas las
plataformas Docker.

Define un token en tu shell y arranca el contenedor con una URL de Node-RED
explícita y un puerto publicado solo en loopback:

```bash
export MCP_HTTP_TOKEN="$(openssl rand -hex 32)"

docker run --rm --name nodered-mcp \
  --publish 127.0.0.1:8090:8090 \
  --volume nodered-backups:/var/lib/nodered-mcp/backups \
  --env MCP_HTTP_TOKEN \
  --env NODERED_URL=http://host.docker.internal:1880 \
  ghcr.io/fgjcarlos/nodered-mcp:latest
```

En Docker Desktop (macOS o Windows), `host.docker.internal` llega a una
instancia de Node-RED que se ejecuta en el host. Envía las solicitudes MCP a
`http://127.0.0.1:8090/mcp` con `Authorization: Bearer $MCP_HTTP_TOKEN`.
El token es obligatorio incluso con un puerto publicado solo en loopback
porque el listener del contenedor se enlaza a todas sus interfaces.

En Docker Engine para Linux, añade el mapeo host-gateway de Docker antes de
usar ese hostname:

```bash
docker run --rm --name nodered-mcp \
  --add-host host.docker.internal:host-gateway \
  --publish 127.0.0.1:8090:8090 \
  --volume nodered-backups:/var/lib/nodered-mcp/backups \
  --env MCP_HTTP_TOKEN \
  --env NODERED_URL=http://host.docker.internal:1880 \
  ghcr.io/fgjcarlos/nodered-mcp:latest
```

Si Node-RED es otro contenedor, usa una red Docker compartida y el nombre de
su servicio o contenedor; funciona tanto en Docker Desktop como en Linux:

```bash
docker network create nodered-mcp
docker network connect nodered-mcp node-red

docker run --rm --name nodered-mcp \
  --network nodered-mcp \
  --publish 127.0.0.1:8090:8090 \
  --volume nodered-backups:/var/lib/nodered-mcp/backups \
  --env MCP_HTTP_TOKEN \
  --env NODERED_URL=http://node-red:1880 \
  ghcr.io/fgjcarlos/nodered-mcp:latest
```

El volumen `nodered-backups` es donde la imagen escribe la copia que hace
antes de cada llamada que muta la configuración de flows (`NODERED_BACKUP_DIR`).
Mantenlo montado: sin
él, las copias viven en la capa escribible del contenedor y se pierden cuando
se recrea. `docker run --rm` borra el contenedor, no el volumen con nombre,
así que recrear el contenedor conserva el historial de copias. La retención
rotativa también conserva la primera instantánea correcta anterior a cambios
de cada proceso/sesión activa del cliente MCP. Los procesos de servidor
separados que comparten un directorio aún pueden podar las instantáneas de sesión ajenas, así
que usa un volumen distinto por instancia de Node-RED.

Sustituye `node-red` por el nombre real del contenedor o servicio de Compose.
No publiques el puerto `8090` más allá de loopback salvo que el firewall del
host y la autenticación del transporte estén configurados para esa exposición.

## Límite de solicitudes HTTP

El transporte HTTP limita las solicitudes a **1 solicitud por segundo por IP de origen**, con una ráfaga de **10**. Los clientes MCP deben inicializar una vez y reutilizar la sesión MCP para las llamadas posteriores, en lugar de volver a inicializar en cada solicitud.

Configura el límite con estas variables de entorno:

| Variable | Por defecto | Descripción |
|---|---:|---|
| `MCP_HTTP_RATE_PER_SEC` | `1` | Solicitudes sostenidas por segundo por IP de origen. |
| `MCP_HTTP_RATE_BURST` | `10` | Máxima ráfaga de solicitudes por IP de origen. |
| `MCP_HTTP_RATE_DISABLED` | `false` | Usa `true` para desactivar el límite de solicitudes. |

## Autenticación de administración de Node-RED

Si Node-RED tiene `adminAuth` habilitado, usa preferentemente `NODERED_USERNAME`
y `NODERED_PASSWORD`. El cliente los intercambia por un token bearer en memoria
y lo renueva automáticamente. Si configuras `NODERED_TOKEN`, este tiene
prioridad, caduca (a los siete días por defecto para los tokens de inicio de
sesión de Node-RED) y debes reemplazarlo manualmente. Usa HTTPS para instancias remotas.

## Documentación

En las [herramientas de pestañas de flujo](./docs/es/tools.md#flujos), como
`get_flow`, pasa `flow_id` o el parámetro original `id`. Si pasas ambos,
deben coincidir. Las herramientas de nodo, como `add_node`, siguen usando
`flow_id` para identificar la pestaña.

La documentación completa está en [`docs/es/`](./docs/es/); el
[índice](./docs/es/README.md) lista todas las páginas. ¿Nuevo en MCP o
Node-RED? Empieza por la [guía de inicio](./docs/es/getting-started.md).

| Doc | Cubre |
|---|---|
| [`docs/es/getting-started.md`](./docs/es/getting-started.md) | ¿Nuevo en MCP o Node-RED? Empieza aquí: qué es esto, instalación, primera conversación |
| [`docs/es/glossary.md`](./docs/es/glossary.md) | Definiciones en lenguaje sencillo de los términos usados en estas docs |
| [`docs/es/architecture.md`](./docs/es/architecture.md) | Árbol de fuentes, dependencias, modelo JSON-opaco, backup antes de escribir |
| [`docs/es/tools.md`](./docs/es/tools.md) | Catálogo de las 44 tools MCP (read / write / action) |
| [`docs/es/configuration.md`](./docs/es/configuration.md) | Variables de entorno y flags de línea de comandos |
| [`docs/es/transports.md`](./docs/es/transports.md) | Transportes stdio y streamable HTTP, bearer auth, OAuth 2.1 |
| [`docs/es/clients.md`](./docs/es/clients.md) | Snippets de configuración por cliente MCP, incluido el uso con [varias instancias de Node-RED](./docs/es/clients.md#varias-instancias-de-node-red) |
| [`docs/es/troubleshooting.md`](./docs/es/troubleshooting.md) | Modos de fallo habituales y cómo recuperarse |
| [`docs/es/roadmap.md`](./docs/es/roadmap.md) | Trabajo abierto, riesgos aceptados, versiones planeadas |

## Seguridad

Dar acceso de escritura a un LLM sobre un runtime de automatización
en marcha exige guardarraíles. Hay tres integrados:

- Los documentos de flow se tratan como JSON opaco — sin structs
  fijos de Go, sin pérdida de campos.
- Cada operación que muta la configuración de flows hace un snapshot completo de la
  configuración antes y falla en cerrado si no puede escribirlo.
  Las operaciones de paleta (`install_node`, `uninstall_node`, `enable_node`,
  `disable_node`) y `inject_node` cambian los módulos instalados o disparan un
  mensaje, no la configuración de flows, y no hacen snapshot.
  Solo permite recuperar la estructura: estos snapshots no recuperan las
  credenciales borradas. Antes de borrar o reemplazar flows, prepara un backup
  externo autorizado que incluya el almacén cifrado de credenciales y sus
  claves/configuración originales; consulta los
  [límites y el procedimiento de recuperación](./docs/es/tools.md#límites-de-la-recuperación-de-copias-de-seguridad).
- Los wires se validan antes de que la escritura llegue al runtime;
  los destinos colgantes se rechazan en la capa MCP.

Las actualizaciones de pestañas (incluidas las ediciones puntuales de nodos)
conservan el orden de las pestañas del editor. Requieren la respuesta de
`/flows` con revisión de la API de administración v2 de Node-RED y despliegan
con `Node-RED-Deployment-Type: flows`, guardando primero un backup de la
configuración exacta usada como base. Una edición puntual se construye sobre
ese mismo snapshot: la pestaña que modifica es la que lleva el despliegue, así
que un cambio que otro editor hizo en una propiedad que la edición no toca
sobrevive a la edición.

Cuando el runtime rechaza un despliegue puntual con HTTP 409
`version_mismatch`, no se aplicó nada, así que la edición se recupera en lugar
de devolverse tal cual: `add_node`, `update_node`, `delete_node`,
`connect_nodes`, `disable_flow` y `enable_flow` vuelven a leer el flow,
reaplican la edición sobre el estado nuevo y redespliegan — como máximo 3
intentos, con una espera corta y aleatoria entre ellos. Bajo escrituras
concurrentes el llamante ya no recibe un 409 en crudo. La reaplicación no es
ciega: si el flow releído ya no contiene el nodo sobre el que se calculó la
edición, o el contenido de ese nodo cambió, la escritura se detiene en lugar de
sobrescribir el valor del otro editor, y responde `another client modified the
flows; retry` (también cuando se agotan los 3 intentos), con el estado 409 y el
número de intentos. Las escrituras de toda la configuración (`update_flow`,
`set_flows`, `restore_backup`) siguen fallando en el primer 409.

Las tools de lectura reintentan los fallos de transporte hasta dos veces. Las
tools mutantes se ejecutan una sola vez: si la conexión se cierra sin una
respuesta completa, la tool informa de un resultado indeterminado y pide
revisar el runtime antes de repetir la operación, porque la acción puede
haberse ejecutado ya.

Arranca con `--read-only` (o `MCP_READ_ONLY=true`) para anunciar
solo las 21 tools de lectura y ocultar todas las mutantes en el
registro. `inject_node` también se oculta: disparar un inject puede
enviar una orden real a un dispositivo real.

Modelo de amenaza completo y checklist de hardening:
[`SECURITY.md`](./SECURITY.md).

## Desarrollo

```bash
go test ./...
go build -o nodered-mcp ./cmd/nodered-mcp
```

Las tareas viven como GitHub Issues. Las decisiones de diseño y
auditorías históricas están bajo [`docs/`](./docs/). Consulta
[`CONTRIBUTING.md`](./CONTRIBUTING.md) para el flujo de trabajo.

## Licencia

MIT. Consulta [`LICENSE`](./LICENSE).
