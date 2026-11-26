# bottero

Bot de WhatsApp que armé en Go sobre [whatsmeow](https://github.com/tulir/whatsmeow). Es un solo binario: la sesión de WhatsApp y la lógica de respuesta viven en el mismo proceso. Corre como servicio de systemd en mi homelab, `hp-g4-vallejos`, una HP con Ubuntu Server y disco rígido conectada por Wi-Fi. No expone puertos: solo abre conexiones salientes hacia WhatsApp.

## Qué hace

Responde con mensajes fijos que salen de la configuración. Nunca inicia una conversación.

La configuración se organiza en **rutas**. Cada ruta tiene un nombre, los chats que atiende (personas, para los privados con ellas, y grupos) y sus reglas: palabras clave, respuesta por defecto, confirmaciones de archivos, aviso de demora y espera antes de responder. Así un mismo número atiende chats distintos con comportamientos distintos. Un chat que no está en ninguna ruta no recibe respuesta. Cada chat está en una sola ruta.

No responde a mensajes del propio número, a ediciones ni a mensajes que no sean texto, imagen o documento. Antes de cada respuesta marca el mensaje como leído y muestra "escribiendo" (ver "Señales de conversación"). Los mensajes que llegaron mientras el bot estaba desconectado se responden al reconectar, salvo los que la persona mandó hace más de 24 horas (ver "Mensajes pendientes").

- **Privados:** responde si el número del remitente está en el `people` de una ruta, con las reglas de esa ruta. Si el texto completo coincide con una palabra clave, responde con la suya; si no, con `default_reply`, o se queda en silencio si está vacío. Responde con texto plano, sin citar.
- **Grupos:** responde solo si el mensaje etiqueta al bot con una mención explícita (`@`) y el grupo está en el `groups` de una ruta. La ruta la decide el grupo: responde a cualquier miembro, esté o no en alguna ruta. Saca del texto las menciones del bot (con su LID y con su número), sin tocar las de otro identificador que empiece con los mismos dígitos, y compara el resto con las palabras clave; si no coincide, responde con `default_reply`, o se queda en silencio si está vacío. La respuesta cita el mensaje que lo etiquetó. Citar un mensaje del bot sin `@` no cuenta como etiqueta.
- **Grupos sin ruta:** silencio total, aunque lo etiqueten.
- **Imágenes y documentos:** se confirman con `image_ack` o `document_ack` de la ruta, con las mismas reglas: en privado, a personas que están en una ruta; en grupos con ruta, cuando el pie etiqueta al bot (y la confirmación cita el archivo). El pie no se compara con las palabras clave, y un archivo nunca recibe la respuesta por defecto. El bot no descarga el archivo: los metadatos vienen en el propio mensaje. Video, audio, notas de voz y stickers solo se registran.

### Mensajes pendientes

whatsmeow entrega los mensajes de a uno: mientras un handler no termina, no procesa el siguiente. Por eso el bot separa recibir de responder.

**Recibir.** El handler aplica las reglas de arriba para saber si el bot atiende el mensaje y elige su ruta. Si lo atiende, lo guarda en `state.db` y recién entonces le avisa a whatsmeow que el mensaje se procesó; whatsmeow lo confirma al servidor, que ya no lo vuelve a entregar. Del mensaje se guarda solo lo que usa la respuesta: el nombre de la ruta, el texto, los metadatos del archivo y, en grupos, lo que va en la cita. El número del remitente no se guarda: ya se usó para elegir la ruta. En la HP, todo lo que hace el handler antes de guardar, incluida la elección de la ruta, tarda de 6 a 18 µs, lo mismo con una ruta que con 51; el handler completo tarda unos 45 ms (p99 de 82 a 90 ms en dos corridas), casi todo el guardado.

- Cada mensaje se identifica por chat e id. Si ya estaba guardado (pendiente o atendido), es una reentrega y no se guarda de nuevo.
- Si la base falla, o si el handler entra en pánico, el bot le avisa a whatsmeow que el mensaje no se procesó. whatsmeow no lo confirma y el servidor lo vuelve a entregar en la próxima conexión. whatsmeow guarda cada mensaje descifrado hasta que el handler termina, así que esa reentrega llega de nuevo al bot en vez de descartarse.

**Responder.** Otra parte del proceso, el worker, toma los mensajes guardados de a uno, en el orden en que llegaron dentro de cada chat. Un mensaje que espera un reintento frena solo a los siguientes de su chat.

1. Si la persona lo mandó hace más de 24 horas, lo cierra sin responder (`expired`).
2. Busca la ruta por su nombre en la configuración que tiene cargada. Si ya no existe (se borró o se renombró antes de un reinicio), lo cierra sin responder (`route_missing`), como un chat sin ruta. Si existe, usa sus reglas actuales: un cambio en una palabra clave vale también para un mensaje que estaba esperando.
3. Decide la respuesta con esas reglas. Si no hay nada que responder, lo cierra (`no_match`).
4. Arma la respuesta, le fija un id y guarda las dos cosas antes de enviar. Si la persona mandó el mensaje hace 15 minutos o más, la respuesta empieza con el `delay_notice` de la ruta, en el mismo mensaje.
5. Marca el mensaje como leído, se marca en línea y muestra "escribiendo". Si la ruta tiene `reply_delay`, espera ese tiempo (ver "Señales de conversación").
6. Envía. Si el envío sale bien, lo cierra. Después vuelve a desconectado.

Si el proceso muere entre enviar y anotar el resultado, al arrancar el worker reenvía la misma respuesta con el mismo id. Probado el 19/11/2026: el servidor acepta el segundo envío y en el teléfono se ve un solo mensaje, en privado y en grupo (iPhone; Android y WhatsApp Web sin probar). Por la misma razón, un cambio en la configuración no cambia una respuesta que ya está armada (se envía aunque su ruta ya no exista), y el aviso de demora se decide una sola vez: una respuesta que salió a tiempo en el primer intento no lo suma en un reintento.

Si el envío falla:

- **Sin conexión:** el intento no cuenta; el worker espera a que whatsmeow reconecte.
- **Errores que no se arreglan reintentando** (el destinatario no está en WhatsApp, el bot no está en el grupo, el grupo no existe, el bot no tiene permiso para escribir): lo cierra como `failed`.
- **El resto** (por ejemplo, la confirmación del servidor no llegó a tiempo): hasta 5 intentos en total, con esperas de 10 s, 30 s, 2 min y 10 min. Después, `failed`.

Al cerrar un mensaje se borran su contenido y su respuesta. Queda una marca, sin remitente ni contenido, durante 14 días (el plazo en que el servidor de WhatsApp puede volver a entregar un mensaje), para reconocer las reentregas. Cuando el worker se queda sin mensajes pendientes, trunca el WAL de `state.db`, donde quedan copias viejas de las páginas con el texto.

**Apagado.** Con `systemctl stop` o `restart`: el worker deja de tomar mensajes, saltea las señales y la espera que falten y termina el envío en curso (hasta 30 s); después el bot se desconecta, espera a que termine un handler en curso y cierra las bases. Un mensaje que llega en esos segundos queda guardado y se responde al arrancar.

El historial que manda el teléfono llega como eventos `HistorySync`, no como mensajes, y nunca se responde.

### Señales de conversación

Antes de enviar una respuesta, el worker le muestra a la persona que tomó el mensaje y que está respondiendo, en este orden:

1. **Leído.** Marca el mensaje como leído. En privado, la persona ve los tildes azules si las confirmaciones de lectura están prendidas en los dos teléfonos, el del número dedicado y el suyo: WhatsApp lo hace recíproco, y si el número dedicado las tiene apagadas whatsmeow marca el mensaje leído solo en los dispositivos propios. En un grupo, la lectura le llega solo al autor del mensaje.
2. **En línea.** Se marca en línea: sin eso, en las pruebas "escribiendo" no apareció (ver abajo).
3. **Escribiendo.** Muestra "escribiendo" en el chat. El mensaje de la respuesta lo borra.

Después espera el `reply_delay` de la ruta, si tiene, y envía. Cuando queda anotado el resultado del envío, vuelve a desconectado.

- Solo reciben señales los mensajes que van a tener respuesta: uno vencido, sin ruta o sin nada que responder no recibe ninguna.
- Las señales salen una sola vez, en el intento que arma la respuesta. Un reintento, o el reenvío después de un reinicio, solo envía la respuesta guardada, sin señales ni espera.
- Si el envío falla (se va a reintentar o se cierra como `failed`) y el bot mostró "escribiendo", lo borra. Sin conexión no intenta ni eso ni volver a desconectado.
- Una señal nunca frena una respuesta: cada una tiene un tope de 10 s, y la que falla queda en el registro y la respuesta sale igual.
- Las señales son las mismas para todas las rutas; no se configuran. En el código, cada señal es una operación del worker y una sola función elige cuáles van para cada mensaje.

**Reacción.** También es una operación del worker, pero ningún mensaje la recibe. Se probó como experimento el 21/11/2026: un 👀 sobre el mensaje, antes de "en línea", que se veía en privado y en grupo. En un grupo marca sobre el mensaje cuál tomó el bot, cosa que no hacen ni la lectura (le llega solo al autor) ni "escribiendo" (no dice a qué mensaje responde). WhatsApp también le puede notificar la reacción a la persona, así que con una respuesta rápida eran dos notificaciones por mensaje. Quedó afuera de las señales fijas; la operación sigue para otros usos, como una reacción que sea la respuesta entera o que marque cómo terminó un pedido.

**En línea solo durante cada respuesta.** whatsmeow no exige estar en línea para mandar "escribiendo", pero el servidor no lo muestra: en el homelab (21/11/2026), sin marcarse en línea, no apareció ni en privado ni en un grupo. Mientras un dispositivo vinculado está en línea, WhatsApp deja de mandar notificaciones al teléfono, según la documentación de otras bibliotecas (sin verificar en el homelab: el número dedicado está en el mismo teléfono que el personal), y los contactos que pueden ver la presencia del número lo ven "en línea". Por eso el bot está en línea solo desde antes del "escribiendo" hasta que anota el resultado del envío. Para marcarse en línea, la sesión necesita el nombre de perfil del número, que llega en la sincronización inicial con el teléfono; si falta, la señal `online` falla con `can't send presence without PushName set`.

En el commit fijado de whatsmeow, la lectura, "escribiendo" y en línea son un solo frame en el socket: no toman el candado de los envíos ni esperan respuesta del servidor. La primera lectura después de arrancar consulta además la configuración de privacidad del número. La reacción, en cambio, es un mensaje completo: toma el candado, se cifra también para el teléfono dedicado y espera la confirmación del servidor, como una respuesta.

**Cuánto se ve "escribiendo".** Desde WhatsApp Web se ve durante toda la espera: los 8 s de `reply_delay` en la prueba del 26/11/2026. En el teléfono que tiene también la cuenta del número dedicado se apagó al segundo, así que ese teléfono no sirve para probarlo. Cuánto dura en una espera larga, sin volver a mandarlo, no está medido.

**Medido en la HP** (26/11/2026, 10 respuestas en privado y 11 en un grupo, sin espera):

- La lectura, en línea, "escribiendo" y desconectado tardan de 0,14 a 0,24 ms de mediana cada una, con un máximo de 0,32 ms. La excepción es la primera lectura después de arrancar: 295 ms, por la consulta de privacidad. En total, las señales le suman menos de 1 ms a cada respuesta.
- La reacción, cuando estaba entre las señales, tardaba lo mismo que enviar la respuesta: 211 a 217 ms de mediana (máximo 487 ms), contra 210 ms de mediana del envío (máximo 728 ms).
- En el registro, cada línea de señal ocupa unos 190 bytes de texto: con la reacción eran 950 bytes por mensaje respondido, y ahora es una línea menos. Las líneas de eventos ocupan más, unos 1,6 KB por mensaje recibido, y en un grupo crecen con cada mensaje, etiquete o no al bot. El journal de la HP ocupa 40 MB en total, con el límite por defecto (10 % del sistema de archivos, hasta 4 GB).

## Puesta en marcha

### Compilar (en la notebook)

Requiere Go 1.27.3 o más nuevo (lo fija `go.mod`).

```sh
git status --short    # tiene que salir vacío
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bottero ./cmd/bottero
```

Sin cgo el binario es estático y no depende de la glibc del homelab. `-s -w` quita la tabla de símbolos y la información de depuración para achicarlo; los stack traces de un panic siguen mostrando funciones y líneas.

`go build` guarda en el binario el commit del que sale y si el árbol tenía cambios (`vcs.modified`). Cualquier línea de `git status --short` lo marca como modificado, también un archivo sin seguimiento. Con el árbol limpio, el binario corresponde a un commit exacto. `go vet ./...` revisa el código, pero no genera el binario.

### Instalar en el homelab (primera vez)

Desde la notebook:

```sh
scp bottero deploy/bottero.service deploy/config.example.json ivan@hp-g4-vallejos:~/
```

En el homelab:

```sh
sudo useradd --system --no-create-home --shell /usr/sbin/nologin bottero
sudo install -m 755 ~/bottero /usr/local/bin/bottero
sudo install -m 644 ~/bottero.service /etc/systemd/system/bottero.service
sudo install -d -m 755 /etc/bottero
sudo install -m 640 -o root -g bottero ~/config.example.json /etc/bottero/config.json
sudoedit /etc/bottero/config.json      # cargar rutas, números y palabras clave (ver "Configuración")
sudo -u bottero /usr/local/bin/bottero check
sudo systemctl daemon-reload
sudo systemctl enable --now bottero
```

El servicio corre como el usuario de sistema `bottero`. `/var/lib/bottero` es solo de ese usuario: systemd la crea si no existe y le cambia el dueño si ya existía. Ahí quedan las dos bases (ver "Bases de datos").

### Configuración

Vive en `/etc/bottero/config.json` (dueño `root`, legible por el grupo `bottero`). El bot la lee solo al arrancar. El repo solo tiene el ejemplo `deploy/config.example.json`; la configuración real no se sube porque tiene números de teléfono.

Para cambiarla, primero se valida y después se reinicia. Con un error, el bot termina con código 4 y systemd no lo reinicia, así que un `restart` con una configuración rota deja el bot caído hasta arreglarla. `check` no toca la sesión ni el servicio en marcha:

```sh
sudoedit /etc/bottero/config.json
sudo -u bottero /usr/local/bin/bottero check      # muestra las rutas o el error
sudo systemctl restart bottero
```

```json
{
  "defaults": {
    "keywords": { "hola": "¡Hola! ...", "ayuda": "...", "ping": "pong" },
    "default_reply": "No entendí. ...",
    "image_ack": "Recibí tu imagen: {mimetype}, {width}×{height}, {size}.",
    "document_ack": "Recibí tu archivo {name}: {mimetype}, {size}.",
    "delay_notice": "Perdón la demora, recién vuelvo a estar en línea."
  },
  "routes": {
    "personal": {
      "people": ["549XXXXXXXXXX"],
      "groups": ["120363...@g.us"],
      "rules": { "delay_notice": "" }
    },
    "familia": {
      "groups": ["120363...@g.us"],
      "rules": { "keywords": { "ayuda": "..." } }
    }
  }
}
```

- `routes`: nombre de la ruta → sus chats y sus reglas. El nombre solo lleva minúsculas, dígitos, `-` y `_`, y es lo que muestra el registro (`route=`). El handler guarda el nombre con cada mensaje: renombrar o borrar una ruta cierra sin respuesta los mensajes de esa ruta que estaban esperando al reiniciar.
  - `people`: números cuyos privados atiende la ruta, en el mismo formato que `pair` (solo dígitos: 549 + código de área + número). El remitente se busca primero como número, después en el identificador alternativo (`sender_alt`) y por último en la relación LID → número que guarda whatsmeow. Estar en una ruta no le da nada a una persona en los grupos.
  - `groups`: JID de los grupos que atiende la ruta (`...@g.us`). El JID de un grupo sale del registro: es el `chat` de cualquier mensaje de ese grupo, o el de la línea `no_route` cuando etiquetan al bot en un grupo que todavía no está en ninguna ruta.
  - `rules`: las reglas de la ruta, con los mismos campos que `defaults`.
- `defaults`: lo que heredan todas las rutas. Un campo que la ruta no pone sale de acá; un texto que la ruta pone en `""` queda apagado. Las palabras clave se mezclan: la ruta suma las suyas a las de `defaults` y, si repite una, gana la de la ruta. No hay forma de quitar una palabra heredada: si una ruta no la quiere, esa palabra va en las rutas que la usan y no en `defaults`.
- `keywords`: palabra clave → respuesta fija. Un mensaje coincide si su texto completo es igual a la palabra clave, sin distinguir mayúsculas ni espacios en los extremos.
- `default_reply`: respuesta a un texto que no es una palabra clave, en privado y cuando etiquetan al bot en un grupo. Vacío significa silencio.
- `image_ack`, `document_ack`: confirmación de una imagen o de un documento (cualquier archivo enviado como documento). Marcadores que el bot completa con los metadatos del mensaje: `{mimetype}` y `{size}` en las dos; `{width}` y `{height}` en `image_ack`; `{name}` y `{pages}` en `document_ack`. Un dato que el mensaje no trae aparece como `?`. Vacía significa que ese tipo no se confirma.
- `delay_notice`: texto que va antes de una respuesta tardía (15 minutos o más desde que la persona mandó el mensaje), separado por una línea en blanco, en el mismo mensaje. Es fijo: la hora de WhatsApp ya muestra cuánto se demoró. Vacío significa que las respuestas tardías van sin aviso.
- `reply_delay`: cuánto espera el bot, mostrando "escribiendo", antes de enviar cada respuesta. Se escribe como una duración de Go: `"8s"`, `"500ms"`, `"1m"`. Vacío o `"0s"` significa sin espera. Sirve para probar las señales, porque las respuestas fijas salen al instante. El bot responde de a un mensaje, así que la espera frena a todos los chats, no solo a los de la ruta: por eso el máximo es 1 minuto. Solo espera el intento que arma la respuesta; un reintento sale sin esperar.

En una ruta no va el número de nada que responda solo, como otro bot. Con la respuesta por defecto, el bot contesta cada texto que recibe en privado, y dos contestadores automáticos se responderían sin parar: justo el envío en ráfaga que pone en riesgo el número.

La configuración se rechaza al arrancar, y `check` lo dice, si:

- falta el archivo, no es JSON válido o tiene algo después del objeto;
- tiene un campo desconocido, un valor del tipo equivocado o `null` en cualquier lugar (para heredar un campo se lo deja afuera; para apagarlo se pone `""`);
- repite una clave en un mismo objeto (dos veces la misma palabra clave, la misma ruta o el mismo campo), o dos palabras clave que solo difieren en mayúsculas o espacios;
- un número, un JID de grupo o un nombre de ruta no tiene el formato de arriba (por ejemplo, el `549XXXXXXXXXX` del ejemplo);
- un chat aparece más de una vez, en la misma ruta o en dos;
- una plantilla usa un marcador que no corresponde a su tipo;
- un `reply_delay` no es una duración, es negativo o pasa de 1 minuto;
- una ruta no tiene nada con qué responder: ni palabras clave, ni respuesta por defecto, ni confirmaciones, contando lo que hereda. El aviso de demora y `reply_delay` no cuentan.

El error dice dónde está, por ejemplo `routes.familia.rules.image_ack: unknown placeholder {mime}`. Una ruta sin chats, o una configuración sin rutas, son válidas: el bot no le responde a nadie de esa ruta, o a nadie.

Al arrancar, y con `check`, el bot escribe una línea por ruta, sin números ni JID: cuántas personas, grupos y palabras clave tiene (`own_keywords` son las que pone la propia ruta) y, para cada texto, si es propio (`own`), heredado (`inherited`) o está apagado (`off`). `reply_delay` dice lo mismo de la espera, y `reply_delay_value` cuánto es.

```
msg="route loaded" component=bottero route=personal people=1 groups=1 keywords=3 own_keywords=0 default_reply=inherited image_ack=inherited document_ack=inherited delay_notice=off reply_delay=off reply_delay_value=0s
```

### Emparejar

El servicio no empareja: si no hay sesión, termina y systemd no lo reinicia. Antes de emparejar se cierra, desde el teléfono, cualquier sesión vinculada anterior del número dedicado.

```sh
sudo systemctl stop bottero
sudo -u bottero /usr/local/bin/bottero pair -phone 549XXXXXXXXXX
sudo systemctl start bottero
```

El número va con código de país, 9, código de área y número, sin `+` y sin `15`. El comando imprime un código de 8 caracteres, que se escribe en el teléfono del número dedicado: Dispositivos vinculados → Vincular un dispositivo → Vincular con número de teléfono. El código dura unos dos minutos; cuando el teléfono lo acepta, el comando termina. La primera conexión, que sube las claves de cifrado iniciales, la hace el servicio al arrancar; en el disco rígido de la HP tardó más de 30 s.

Si ya hay una sesión guardada, `pair` no hace nada. Para volver a emparejar: desvincular el dispositivo desde el teléfono, detener el servicio y borrar la base (`sudo rm /var/lib/bottero/session.db*`).

## Mantenimiento

### Actualizar el binario

Con el binario recién compilado en la notebook:

```sh
# notebook
scp bottero ivan@hp-g4-vallejos:~/
# homelab
sudo install -m 755 ~/bottero /usr/local/bin/bottero && rm ~/bottero
sudo systemctl restart bottero
```

`install` reemplaza el archivo aunque el servicio esté corriendo. Borrar `~/bottero` después evita volver a instalar una copia vieja. Si cambia `deploy/bottero.service`, se copia igual a `/etc/systemd/system/` y se corre `sudo systemctl daemon-reload` antes de reiniciar.

Si la versión nueva cambia el formato de la configuración (como la que introdujo las rutas), antes de instalarla se pasa la configuración al formato nuevo y se valida con el binario nuevo, que todavía está en `~/bottero`: `sudo ~/bottero check`. El servicio en marcha no lee la configuración hasta el reinicio, así que se puede editar mientras corre.

### Verificar qué binario corre

```sh
grep -ao 'vcs\.[a-z]*=[^[:space:]]*' /usr/local/bin/bottero | sort -u
grep -ao '?_pragma=[a-z_]*([^)]*)\(&_pragma=[a-z_]*([^)]*)\)*\(&_txlock=\(immediate\|deferred\|exclusive\)\)\?' /usr/local/bin/bottero
stat -c '%y' /usr/local/bin/bottero; systemctl show bottero -p ActiveEnterTimestamp
```

- `vcs.revision` tiene que coincidir con `git rev-parse HEAD` en la notebook, y `vcs.modified` tiene que ser `false`.
- El segundo comando muestra las cadenas de conexión de las dos bases tal como quedaron compiladas. La de la sesión es la que empieza con `foreign_keys(1)`.
- Si el servicio arrancó después de la fecha del binario, lo que corre es lo que está en disco.

Los dos `grep` sirven igual sobre el `bottero` de la notebook, antes de copiarlo.

### Tests

En la notebook; el homelab no tiene Go instalado:

```sh
go test ./...
```

Algunos tests abren bases SQLite reales, y en el homelab muestran cómo responde el disco rígido:

- `internal/session/store_test.go`, con la cadena de conexión de la sesión: reproducen el choque entre conexiones que describe "Bases de datos".
- `internal/session/securedelete_test.go`: el buffer de mensajes descifrados de whatsmeow, con y sin `secure_delete`: cuánto tarda cada escritura y dónde queda el texto después de borrarlo (`TestSessionBufferWrites`).
- `internal/session/timing_test.go`: cuánto tarda el handler completo por mensaje, con `state.db` en disco (`TestHandlerTimes`); cuánto de eso es la admisión, todo lo que pasa antes del guardado, incluida la elección de la ruta (`BenchmarkAdmission`); y cuánto tarda el worker en encontrar las reglas de la ruta y decidir (`BenchmarkAnswer`). Los benchmarks corren con una ruta y con 51, para mostrar que elegir la ruta no crece con la configuración.
- `internal/state`: la base de estado, incluido que el texto de un mensaje cerrado no quede en ningún archivo y cuánto espera un guardado del handler mientras el worker escribe.

```sh
# notebook
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -trimpath -o /tmp/session.test ./internal/session
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -trimpath -o /tmp/state.test ./internal/state
scp /tmp/session.test /tmp/state.test ivan@hp-g4-vallejos:~/
# homelab
mkdir -p ~/bottero-test
TMPDIR=~/bottero-test ./session.test -test.v -test.run 'TestOpenStore|TestSession|TestDeferred|TestHandlerTimes' -test.bench 'BenchmarkAdmission|BenchmarkAnswer' -test.benchmem
TMPDIR=~/bottero-test ./state.test -test.v
rm -rf ~/bottero-test session.test state.test
```

`TMPDIR` lleva las bases de prueba al disco rígido. El binario de test va a `/tmp` en la notebook porque `.gitignore` no lo cubre.

### Bases de datos

Las dos viven en `/var/lib/bottero`, en modo WAL (cada una con sus archivos `-wal` y `-shm`).

- **`session.db`**: la sesión de whatsmeow (credenciales, claves de cifrado, contactos, relación LID → número y los mensajes descifrados mientras el bot los procesa). La cadena de conexión agrega tres ajustes:
  - `_txlock=immediate`: cada transacción toma el bloqueo de escritura al empezar. whatsmeow descifra cada mensaje en una transacción que primero lee la sesión de cifrado y después la escribe. Con el `BEGIN` común, si otra conexión está escribiendo, SQLite le responde `SQLITE_BUSY` al instante, sin esperar el `busy_timeout`, y el mensaje no se descifra. Pasó en la sincronización inicial, mientras whatsmeow guardaba los nombres de contactos de a uno. `TestDeferredTransactionsFailAtOnce` documenta esa falla: si empieza a fallar después de actualizar el driver, SQLite cambió ese comportamiento y conviene revisar la razón de este ajuste.
  - `synchronous=NORMAL`: un commit no espera el fsync del disco; el fsync queda para los checkpoints. Un corte de luz puede deshacer los últimos commits que el sistema todavía no había escrito en el disco. La base no se corrompe, y una caída o un reinicio del proceso no pierden nada.
  - `secure_delete`: lo que se borra se pisa con ceros en el archivo de la base. whatsmeow guarda el texto de cada mensaje que descifra, de cualquier chat, esté o no en una ruta. Cuando el handler termina, lo borra (lo deja en `NULL`) y conserva solo un hash durante 14 días, para reconocer una reentrega. Sin este ajuste, los bytes quedaban en el espacio libre de las páginas. Medido en la HP en dos corridas (`TestSessionBufferWrites`): las medianas con y sin el ajuste difieren en decenas de µs, a veces a favor y a veces en contra, así que el costo no se distingue de la variación entre corridas. Las demoras largas, de 33 a 45 ms en el p99 y de 200 a 270 ms como máximo, son los checkpoints y aparecen con o sin el ajuste.
  - Pendiente: el WAL (`session.db-wal`) sigue guardando copias de esas páginas hasta que otras escrituras las pisan, o hasta que el bot se apaga de forma limpia y SQLite borra el archivo al cerrar la última conexión. Un corte de luz lo deja. Se decide antes de entrar a grupos con otras personas.
- **`state.db`**: los mensajes que esperan respuesta y las marcas de los ya atendidos (ver "Mensajes pendientes"). La cadena de conexión agrega:
  - `synchronous=FULL`: cada commit espera a que el WAL esté en disco. Un mensaje guardado ya está confirmado a WhatsApp, que no lo va a volver a entregar, así que el guardado tiene que sobrevivir a un corte de luz. En la HP, un guardado tarda unos 45 ms (p99 de 67 a 78 ms); mientras el worker escribe sin parar, unos 90 ms (p99 de 179 ms).
  - `secure_delete`: lo que se borra se pisa con ceros en el archivo de la base.
  - `_txlock=immediate`: por la misma razón que en la sesión. Hoy no hace falta, porque la base usa una sola conexión y el handler y el worker se turnan dentro del proceso.
  - La versión del esquema va en `user_version`. Al pasar de la versión anterior, los ids de la tabla `answered` se convierten en marcas con resultado `answered`.

### Reinicios y reconexión

- Ante una caída de red, whatsmeow reconecta solo y espera 2 segundos más después de cada intento fallido. Si al arrancar no hay red, sigue intentando de la misma forma.
- Si el proceso termina con error, systemd lo reinicia a los 10 segundos.
- Código de salida 3: no hay sesión, o WhatsApp la cerró de forma definitiva (desvinculado desde el teléfono, baneo temporal, otro proceso con la misma sesión, cliente desactualizado). systemd no lo reinicia, porque reintentar no lo arregla; el motivo queda en el journal.
- Código de salida 4: la configuración falta o es inválida. Tampoco se reinicia.

### Correr a mano

Antes se detiene el servicio: dos procesos con la misma sesión hacen que WhatsApp corte uno de los dos.

```sh
sudo systemctl stop bottero
sudo -u bottero /usr/local/bin/bottero run
```

## Registro de eventos

El bot escribe en stdout una línea por evento, en formato `clave=valor`. Como servicio, esa salida va al journal del sistema. El campo `component` separa cuatro fuentes:

- `component=event`: cada evento que entrega whatsmeow.
- `component=responder`: una línea por cada decisión sobre un mensaje que el bot respondería (ver abajo).
- `component=whatsmeow`: logs internos de la biblioteca, con `module` indicando la parte (Client, Socket, Database...).
- `component=bottero`: mensajes del propio bot (arranque, configuración cargada con una línea por ruta, apagado, errores). La línea de arranque muestra la versión de whatsmeow compilada.

```sh
journalctl -u bottero -o cat -f                         # en vivo
journalctl -u bottero -o cat -b                         # desde el último arranque de la máquina
journalctl -u bottero -o cat | grep component=event     # solo los eventos
```

`-o cat` muestra las líneas tal como las escribe el bot, sin el prefijo del journal. El journal sobrevive a los reinicios si existe `/var/log/journal`.

El registro guarda metadatos de todos los mensajes. El texto (campo `text`) se agrega solo en los mensajes privados de personas que están en una ruta y en todos los mensajes de los grupos que están en una ruta. El filtro busca la ruta igual que el handler.

### Decisiones (`component=responder`)

Solo para mensajes privados de texto, imágenes o documentos de personas que están en una ruta y para mensajes de grupo que etiquetan al bot. Los mensajes de grupo sin etiqueta no generan línea de decisión, y los privados de números sin ruta tampoco. Un mensaje que el bot atiende deja dos líneas: `queued` cuando el handler lo guarda, y la del resultado cuando el worker lo cierra. Todas las líneas de un mensaje atendido llevan `route`, el nombre de su ruta. El campo `outcome` dice qué pasó:

| `outcome` | Qué significa |
|---|---|
| `queued` | El handler guardó el mensaje; el worker lo va a responder. En privados, `matched_via` dice por qué identificador se reconoció al remitente (`sender`, `sender_alt` o `lid_map`); en grupos, `mentioned_as` dice con cuál identidad del bot llegó la mención (`lid` o `pn`). |
| `replied` | Respondió. Incluye `keyword` (vacío si usó la respuesta por defecto), `default_reply`, `delay_notice` (si la respuesta llevó el aviso de demora), `reply_id` (el id del mensaje enviado), `attempt` (en qué intento salió), `waited` (cuánto pasó desde que se guardó, con las señales y la espera incluidas) y `send_took` (cuánto tardó el envío de la respuesta), además de `matched_via` o `mentioned_as`. |
| `file_ack` | Confirmó una imagen o un documento. `media` dice cuál (`image` o `document`); incluye `delay_notice`, `reply_id`, `attempt`, `waited` y `send_took`. Si la plantilla de ese tipo está vacía, la decisión es `no_match` con `media`. |
| `no_match` | El texto no coincide con ninguna palabra clave y la ruta tiene `default_reply` vacío, o la plantilla del tipo de archivo está vacía. Silencio. |
| `no_route` | Etiquetaron al bot en un grupo que no está en ninguna ruta. Silencio; no se guarda. El `chat` es el JID para agregarlo a una ruta. |
| `route_missing` | La ruta del mensaje ya no está en la configuración: se borró o se renombró entre que el handler lo guardó y el worker lo tomó, o lo guardó una versión sin rutas (`route=""`). Silencio. |
| `duplicate` | El mensaje ya estaba guardado; es una reentrega. Silencio. |
| `retry` | El envío falló y se va a reintentar. Incluye `attempt`, `err` y `next_attempt`. |
| `send_deferred` | No había conexión para enviar. El intento no cuenta; se reintenta al reconectar. |
| `failed` | El bot dejó de intentar: un error que no se arregla reintentando, o el quinto intento fallido. Incluye `attempt` y `err`. |
| `expired` | La persona lo mandó hace más de 24 horas. `age` dice cuánto. Silencio. |
| `save_error` | El handler no pudo guardar el mensaje. whatsmeow no lo confirma y el servidor lo vuelve a entregar en la próxima conexión. |
| `handler_panic` | El handler entró en pánico; incluye `panic` y `stack`. Igual que `save_error`, el mensaje vuelve en la próxima conexión. |
| `state_error` | Error de la base `state.db` en el worker. El mensaje queda como estaba y el worker lo vuelve a tomar a los 5 segundos. |

Con `msg=state` aparecen dos líneas más: `outcome=pruned` cuando se borran marcas de más de 14 días (`records` dice cuántas) y `outcome=state_error` cuando falla la base fuera de un mensaje.

### Señales (`component=responder`, `msg=signal`)

Cada señal enviada o fallida deja una línea, con el `id`, el `chat` y la `route` del mensaje. Un mensaje respondido sin problemas deja cuatro: `read`, `online`, `typing` y, después de la línea de la respuesta, `offline`.

| Campo | Qué es |
|---|---|
| `outcome` | `sent` si salió; `failed` si no, con nivel WARN y el error en `err`. |
| `signal` | `read`, `online`, `typing`, `paused` (borra el "escribiendo" después de un envío fallido) u `offline`; `reaction` si se vuelve a usar. |
| `took` | Cuánto tardó la señal. Como el bot responde de a un mensaje, es lo que la señal le suma a la respuesta. |
| `emoji`, `reaction_id` | Solo en `reaction`: el emoji y el id del mensaje de la reacción. |

```
msg=signal component=responder outcome=sent signal=read id=3A... chat=...@lid route=personal took=1.2ms
msg=signal component=responder outcome=sent signal=typing id=3A... chat=...@lid route=personal took=210µs
```

### Campos de un mensaje (`type=Message`)

| Campo | Qué es |
|---|---|
| `time` | Cuándo lo recibió el bot. |
| `msg_time` | El momento que WhatsApp le asigna al mensaje. |
| `offline_sync` | `true` si llegó durante la puesta al día después de reconectar (mensajes enviados mientras el bot estaba desconectado). |
| `scope` | `private`, `group`, `broadcast`, `status`, `newsletter` u `other`, según el servidor del JID del chat. |
| `chat` | JID del chat, tal como llega. |
| `sender` | JID del remitente, tal como llega (número `@s.whatsapp.net` o LID `@lid`). |
| `sender_alt` | La otra forma del remitente, si whatsmeow la trae. |
| `recipient_alt` | En privados, la otra forma del destinatario, si viene. |
| `addressing` | Modo de direccionamiento del mensaje: `pn` (número) o `lid`. |
| `from_me` | `true` si lo envió el propio número (desde el teléfono o desde el bot). |
| `id` | Identificador del mensaje. |
| `wa_type`, `media_type` | Tipo y tipo de medio que declara el propio mensaje en el protocolo. |
| `kind` | Qué parte del mensaje trae el contenido: `text`, `extended_text` (texto con menciones, respuestas o vista previa de enlaces), `image`, `document`, `video`, `audio`, `sticker`, `reaction`, `protocol`, etc. |
| `edit` | Presente si el mensaje es una edición, un mensaje fijado o una eliminación (el valor es el código que usa el protocolo). |
| `mentions` | JID mencionados, tal como llegan. |
| `quoted_id`, `quoted_from` | Si el mensaje cita a otro (una respuesta): id y autor del mensaje citado, tal como llegan. |
| `quoted_bot` | Presente si el mensaje citado es del bot: `lid` o `pn`, según la forma en que llegó el autor. |
| `mime`, `size` | En imágenes, documentos, video, audio y stickers: tipo de archivo y tamaño en bytes, tal como vienen en el mensaje. |
| `width`, `height` | Imágenes y video. |
| `pages` | Documentos (0 si el mensaje no lo trae). |
| `seconds`, `voice_note` | Duración de video y audio; `voice_note` indica una nota de voz. |
| `animated` | Stickers. |
| `has_caption` | Si el archivo vino con pie. |
| `caption`, `file_name` | Pie y nombre del archivo. Cuentan como contenido: solo donde también se registra `text`. |
| `text` | Texto del mensaje. Solo en privados de personas que están en una ruta y en grupos que están en una ruta. |

### Otros eventos con campos propios

- `UndecryptableMessage`: los mismos metadatos de un mensaje, más `is_unavailable` y `decrypt_fail_mode`. whatsmeow le pide al remitente que lo reenvíe, así que el mismo `id` puede aparecer después como `Message`.
- `Connected`: `self_pn` y `self_lid`, las dos identidades del bot.
- `Receipt`: chat, remitente, `receipt_type` (`delivered`, `read`, ...), cantidad de mensajes y `msg_time`.
- `OfflineSyncPreview` / `OfflineSyncCompleted`: inicio y fin de la puesta al día, con los totales que anuncia el servidor.
- `HistorySync`: tipo de sincronización, cantidad de conversaciones, número de tramo y progreso.
- `JoinedGroup` / `GroupInfo`: JID del grupo (de ahí salen los JID para el `groups` de una ruta), quién hizo el cambio y, al entrar, el modo de direccionamiento del grupo.
- Desconexiones definitivas (`LoggedOut`, `StreamReplaced`, `TemporaryBan`, ...): el motivo.

El resto de los eventos se registra solo con su tipo.
