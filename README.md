# Kproxy

Kproxy captura el tráfico HTTP de un pod de Kubernetes con [mitmproxy](https://mitmproxy.org) sin reiniciarlo. Corre como un pod más en tu namespace y te da una UI sencilla: eliges un Deployment, un Service o un pod, indicas el puerto y pulsas **Capturar**. Después abres mitmweb desde la misma UI para ver, repetir y editar las peticiones.

## Cómo funciona

Kproxy es un control plane escrito en Go. Sus permisos se limitan a un namespace. Tiene dos formas de interceptar el tráfico.

### Modo contenedor efímero (principal)

1. Kproxy añade al pod un [contenedor efímero](https://kubernetes.io/docs/concepts/workloads/pods/ephemeral-containers/) con la imagen `kproxy-mitm`. El pod no se reinicia.
2. El agente comparte la red del pod e instala reglas `iptables`:
   - **Entrante:** el tráfico que llega al puerto elegido se redirige a mitmproxy en modo transparente, que lo reenvía a la aplicación.
   - **Saliente:** las conexiones de la aplicación a los puertos indicados (por defecto `80`) también pasan por mitmproxy.
3. mitmproxy corre con un uid propio (2307) que se excluye de la redirección, para no crear bucles.
4. Al parar, el agente quita las reglas y termina.

Necesita la capacidad `NET_ADMIN`. Hay dos limitaciones de Kubernetes que conviene saber:

- Un contenedor efímero **no se puede borrar**. Al parar la captura queda terminado en el pod hasta que el pod se recrea. No consume recursos.
- Los clústeres con Pod Security `restricted` (o `baseline`) no permiten `NET_ADMIN`. En ese caso se usa el modo Service.

### Modo Service (alternativa sin permisos especiales)

1. Kproxy crea un Service "sombra" (`kproxy-<id>-orig`) con el selector original, que apunta a los pods de la aplicación.
2. Crea un pod `kproxy-<id>-mitm` con mitmproxy en modo reverse proxy hacia el Service sombra. El pod cumple Pod Security `restricted`.
3. Cuando ese pod está listo, cambia el selector y los `targetPort` del Service para que apunten a mitmproxy. Guarda el estado original en la anotación `kproxy.io/original-service`.
4. Al parar, restaura el Service y borra el pod y el Service sombra.

En este modo solo se ve el tráfico que entra **a través del Service**. El puerto elegido se captura como HTTP; el resto de puertos del Service se reenvía como TCP sin mostrarse.

Si gestionas el Service con Helm, Argo CD o Flux, puede que reviertan el cambio mientras la captura está activa.

### Modo automático

Es el que usa la UI por defecto. Intenta el contenedor efímero y, si falla (por ejemplo, porque falta `NET_ADMIN`), pasa al modo Service si hay un Service que exponga ese puerto.

### Ver el tráfico

Kproxy hace de proxy hacia el mitmweb de cada captura. El botón **Ver tráfico** abre mitmweb en la misma dirección que Kproxy, sin `port-forward` adicionales. Una barra abajo a la derecha indica qué captura estás viendo y te lleva de vuelta. En mitmweb puedes:

- ver peticiones y respuestas;
- repetir una petición (tecla `r`);
- editarla y volver a enviarla (tecla `e`, y después `r`);
- interceptar peticiones al vuelo con un filtro en *Intercept*.

## Instalación

```sh
# Elige el namespace que quieres observar
cd deploy && kustomize edit set namespace mi-namespace && cd ..
kubectl apply -k deploy/

# Abrir la UI
kubectl -n mi-namespace port-forward svc/kproxy 8080:80
# http://localhost:8080
```

Si prefieres no usar kustomize, edita `namespace` en `deploy/kustomization.yaml`.

Para proteger la UI con contraseña, crea un Secret `kproxy` con la clave `password` y descomenta `KPROXY_PASSWORD` en `deploy/kproxy.yaml`. El usuario puede ser cualquiera.

### Imágenes

El workflow de GitHub Actions publica dos imágenes en GHCR al hacer push a `main`:

- `ghcr.io/anmaso/kproxy`: el control plane.
- `ghcr.io/anmaso/kproxy-mitm`: mitmproxy 11.0.2 con `iptables` y el agente (`images/mitm`).

Si los paquetes de GHCR quedan privados, hazlos públicos o añade un `imagePullSecret`.

## Configuración

| Variable | Por defecto | Descripción |
|---|---|---|
| `KPROXY_NAMESPACE` | namespace del pod | Namespace que se observa |
| `KPROXY_MITM_IMAGE` | `ghcr.io/anmaso/kproxy-mitm:latest` | Imagen del agente |
| `KPROXY_PASSWORD` | vacío | Contraseña de la UI (autenticación básica) |
| `KPROXY_DEFAULT_OUTBOUND_PORTS` | `80` | Puertos salientes capturados si la petición no indica otros |
| `KPROXY_AGENT_PROXY_PORT` / `_WEB_PORT` / `_CONTROL_PORT` | `15080` / `15081` / `15082` | Puertos del agente dentro del pod. Cámbialos si chocan con los de tu aplicación |
| `KPROXY_REVERSE_PORT_BASE` | `15100` | Primer puerto del pod de mitmproxy en modo Service |
| `KPROXY_LISTEN` | `:8080` | Dirección de escucha |

## Requisitos de red

Kproxy habla con el agente directamente en la IP del pod (puertos `15081` y `15082`). Si el namespace tiene NetworkPolicies, permite ese tráfico desde el pod de Kproxy.

## API

La UI usa una API JSON bajo `/_kproxy/api/`:

- `GET /targets`: pods, Deployments y Services del namespace.
- `GET /captures`: capturas y su estado.
- `POST /captures`: `{"kind":"deployment","name":"web","port":8080,"mode":"auto","outboundPorts":[80]}`. `pod` es opcional.
- `DELETE /captures/{id}`: para la captura y deshace los cambios.

El estado se guarda en el ConfigMap `kproxy-state`. Si Kproxy se reinicia, las capturas siguen activas; si se reinicia a mitad de arrancar o parar una, la deshace. Al arrancar, también restaura cualquier Service que quedara redirigido sin una captura activa.

## Limitaciones de esta versión

- Solo HTTP en claro. TLS queda para más adelante.
- Una captura por pod en modo efímero y una por Service en modo Service.
- mitmweb no tiene autenticación propia: es accesible desde dentro del clúster en la IP del pod mientras dura la captura.
- Las reglas `iptables` usan el backend nf_tables. Pods que ya tengan reglas iptables-legacy en su red (por ejemplo, con algunas mallas de servicio) pueden no funcionar en modo efímero.

## Desarrollo

```sh
go test ./...
go run ./cmd/kproxy     # usa tu kubeconfig si no está dentro del clúster
```

`internal/server` incluye una prueba contra un mitmweb real: `KPROXY_TEST_MITMWEB=ip:15081 go test ./internal/server -run RealMitmweb`.
