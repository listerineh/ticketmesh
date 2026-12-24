# ticketmesh

[![ci](https://github.com/listerineh/ticketmesh/actions/workflows/ci.yml/badge.svg)](https://github.com/listerineh/ticketmesh/actions/workflows/ci.yml)
[![commitlint](https://github.com/listerineh/ticketmesh/actions/workflows/commitlint.yml/badge.svg)](https://github.com/listerineh/ticketmesh/actions/workflows/commitlint.yml)
![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)
![Node](https://img.shields.io/badge/Node-22-339933?logo=nodedotjs&logoColor=white)
![Python](https://img.shields.io/badge/Python-3.12-3776AB?logo=python&logoColor=white)
![NATS](https://img.shields.io/badge/NATS-JetStream-27AAE1?logo=natsdotio&logoColor=white)
![gRPC](https://img.shields.io/badge/gRPC-buf-244c5a?logo=grpc&logoColor=white)
![OpenTelemetry](https://img.shields.io/badge/OpenTelemetry-OTLP-425CC7?logo=opentelemetry&logoColor=white)

[English](README.md) · **Español**

Backend distribuido de venta de entradas para **flash sales**: miles de compradores compiten por los mismos asientos en poco tiempo, y el sistema nunca debe vender un asiento dos veces.

Es un proyecto de aprendizaje y portfolio, construido desde cero en slices verticales delgados. El gateway, el servicio de auth y su sidecar, los eventos y las sagas y el pipeline de observabilidad se construyen aquí, sin frameworks que escondan cómo funcionan. Cada fase corre de punta a punta en Docker Compose y trae tests contra dependencias reales.

> **Estado:** las fases 0 a 9 y 11 a 16 están listas, y la fase 17, pagos reales, está en curso. El stack tiene:
> - un gateway con rate limiting, circuit breakers y deadlines;
> - el catálogo, auth y observabilidad;
> - roles y cuentas de negocio: un admin crea un negocio, solo sus miembros publican y listan sus eventos (los borradores son privados del negocio), y las sesiones se renuevan con refresh tokens que rotan (fase 11);
> - flujos asíncronos sobre NATS JetStream;
> - holds de asientos con la no sobreventa probada por tests;
> - órdenes idempotentes por gRPC con identidad de servicio, y una saga de pagos con compensaciones;
> - pago en la página del propio proveedor, con un webhook firmado: Stripe en modo de prueba, y un doble local para que todo corra sin cuenta ni claves (fase 17, en curso);
> - notificaciones en vivo por WebSocket, probadas con k6;
> - códigos de referido con descuento: visitas por enlace, órdenes con el precio del código (también gratis), resultados por código (fase 15);
> - Terraform para GCP, probado con providers mock pero todavía sin aplicar.
>
> 2026-12-23: fase 17, slice (c), con F7 de TicketStudio: "reembolsado" significa que el proveedor devolvió el dinero. Un reembolso que retiene sigue en `refunding` hasta que su webhook o una revisión digan otra cosa, y uno que falla, aunque antes haya salido bien, aparece enseguida en Problemas del admin, hasta que una persona lo repita en el proveedor. Un evento cancelado deja de cobrar: sus páginas de pago abiertas se cierran, y las tarjetas rechazadas se cuentan. `make e2e` pasó en 132.6 s, con 100 órdenes pagadas en la página reembolsadas 1.13 s después de cancelar y una página abierta cerrada en 158 ms, y el e2e de TicketStudio pasó contra este stack, 236 tests ([cómo termina un pago](docs/architecture.md#how-a-payment-on-the-providers-page-ends)). Sigue el slice (d): la primera corrida contra el propio Stripe, en modo de prueba, y su conexión para GCP.
>
> 2026-12-23: fase 17, slice (b): haga lo que haga el webhook del proveedor, a ningún comprador se le cobra sin darle asientos o un reembolso. Veinte copias pagan una vez, uno falso, alterado o viejo no cambia nada, y el que nunca llega se descubre preguntando al proveedor: por todo el stack, esa orden quedó pagada en 24.2 s (presupuesto 30 s). Cuando una orden vence, `payments` cierra su página, y el dinero que aun así llega se reembolsa, en 3.2 s. El webhook tiene su propio límite de peticiones, y cada pago se cuenta según quién lo descubrió, así que se nota si los webhooks dejan de llegar. `make e2e` pasó en 118.3 s ([cómo termina un pago](docs/architecture.md#how-a-payment-on-the-providers-page-ends)).
>
> 2026-12-23: fase 17, slice (a), con F7 de TicketStudio: un comprador paga en la página del proveedor y vuelve a una orden que pasa a "Pagado". `payments` abre la sesión, la orden muestra el enlace solo a su comprador, y solo un webhook con firma válida cierra el pago. `psp-sandbox` responde las llamadas de Stripe en un portátil y en CI, así que el código que hablará con Stripe es el que se prueba ([ADR 0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md)). `make e2e` pasó en 91.8 s, y el e2e de TicketStudio pasó contra este stack, 232 tests: Pagar → la página de pago en 863 ms en el p95 (objetivo 2 s), aprobar → "Pagado" en pantalla en 721 ms (objetivo 1.5 s; [hechos verificados de TicketStudio](https://github.com/listerineh/ticketstudio/blob/main/docs/verified-facts.md)). Todavía no se ha probado contra Stripe: eso es el slice (d).
>
> 2026-12-23: las fases 13 y 16 están listas, con F6 de TicketStudio, la consola de admin. El servicio nuevo `reporting` cuenta lo que vende la plataforma a partir de los mensajes de los otros servicios, y ningún servicio lo espera ([ADR 0015](docs/adr/0015-reporting-service.md)). Los admins leen los ingresos por día o por negocio, y un negocio lee las ventas de su evento por bloque. Los admins también ven lo que falló y envían de nuevo un mensaje muerto, una sola vez, con un motivo; el registro de auditoría ahora tiene también los negocios nuevos y los reintentos (C24, C26). `make e2e` pasó en 87.7 s, con una venta en los números de su negocio 768 ms después en el p95 (objetivo 5 s), y el e2e de TicketStudio pasó contra este stack, 229 tests ([hechos verificados](docs/verified-facts.md)). Sigue en la hoja de ruta: la fase 17, una pasarela de pagos real; la fase 10, el primer apply en GCP, sigue abierta.
>
> 2026-12-22: fase 13, slice (c), con F6 de TicketStudio: un admin cancela un evento de forma definitiva, con un motivo (C23). `inventory` lo cierra y `orders` reembolsa cada orden pagada una sola vez, sin importar las reentregas; una orden pagada después de la cancelación se encuentra en la siguiente pasada del worker, y cada comprador recibe el motivo por el socket ([ADR 0007](docs/adr/0007-payment-saga-by-events.md)). `make e2e` pasó en 72.4 s, con 100 órdenes pagadas reembolsadas 728 ms después de la cancelación, y el e2e de TicketStudio pasó contra este stack, 213 tests ([hechos verificados](docs/verified-facts.md)).
>
> 2026-12-22: fase 13, slice (b), con F6 de TicketStudio: un admin encuentra cualquier evento (C21), saca de la venta uno publicado con un motivo (C22) y lee lo que hicieron los admins (C24). Una sola transacción en `catalog` cambia el evento, escribe la fila de auditoría y deja el mensaje en cola; `inventory` rechaza entonces reservas nuevas, libera las abiertas y mantiene vendidos los asientos vendidos ([ADR 0014](docs/adr/0014-unpublish-and-the-audit-log.md)). Cada orden guarda una copia de su evento, así que una orden pagada sigue nombrando un evento sin página pública. `make e2e` pasó en 58.7 s, el asiento reservado quedó libre en el mapa en vivo 6.6 ms después de la respuesta, y el e2e de TicketStudio pasó contra este stack, 205 tests ([hechos verificados](docs/verified-facts.md)).
>
> 2026-12-21: la fase 13 empezó con el slice (a) de F6 de TicketStudio, la consola de admin: identity lista todos los negocios para los admins, del más nuevo al más viejo, con su primer miembro (C20). El e2e de los dos repos pasó ([hechos verificados](docs/verified-facts.md)).
>
> 2026-12-21: la pasada de desktop de TicketStudio terminó; su slice (c) (las páginas del Studio: los eventos, los venues y los códigos de referido como tablas, la página de un evento y los códigos junto a un formulario) tampoco necesitó cambios aquí. El contrato no cambió, `make e2e` pasó, y el e2e de TicketStudio pasó contra este stack, 180 tests, con tocar → reservar en p95 36 ms y Pagar → "Pagada" en p95 812 ms ([datos verificados de TicketStudio](https://github.com/listerineh/ticketstudio/blob/main/docs/verified-facts.md)).
>
> 2026-12-20: la pasada de desktop de TicketStudio, slice (b) (las páginas de la boletería diseñadas para desktop: la página del evento y el selector de asientos junto a sus datos, el checkout y la orden junto a su total, Mis entradas como tabla), tampoco necesitó cambios aquí: el contrato no cambió y el e2e de TicketStudio pasó contra este stack, 180 tests, con tocar → reservar en p95 36 ms y Pagar → "Pagada" en p95 567 ms.
>
> 2026-12-18: la pasada de desktop de TicketStudio, slice (a) (una grilla, el shell, el Studio como app con sidebar, movimiento), no necesitó cambios aquí: el contrato HTTP es el mismo, byte a byte en los dos repos, y el e2e de TicketStudio pasó contra este stack, 178 tests con todos los tiempos dentro del presupuesto ([datos verificados de TicketStudio](https://github.com/listerineh/ticketstudio/blob/main/docs/verified-facts.md)).

> Lista el 2026-12-16: la fase 15, referidos y descuentos, junto con la F5 de TicketStudio. Un servicio nuevo, `promotions` (Go sobre PostgreSQL, detrás de su propio sidecar de identidad, [ADR 0013](docs/adr/0013-promotions-service.md)), guarda los códigos de referido de cada negocio (C16): únicos en toda la plataforma, como mucho 100 por evento, cada uno con un descuento opcional fijo o en porcentaje y un tope de entradas. Sabe de qué negocio es cada evento, su slug y su moneda por `catalog.event.published`, así que nunca llama a catalog. Un enlace abierto (C17) es una ruta pública que responde el evento del código y cuenta una visita por código, visitante y día UTC; el visitante es un SHA-256 del id aleatorio de visitante de TicketStudio, nunca una IP. `orders` pone el precio de una orden con código (C18): le pide el descuento a `promotions`, rechaza un total que el comprador no vio, reserva las entradas contra el tope (se devuelven si la orden se cancela o expira) y paga una orden gratis sin pago. `promotions` cuenta una vez cada orden pagada con código, desde `orders.order.paid`, y responde los resultados por código (C19): visitas, órdenes pagadas, entradas y descuento dado, con un total. En el último slice `make e2e` pasó en 55,6 s con los resultados revisados a través del gateway, y el e2e de TicketStudio pasó contra este stack (168 pasaron; [hechos verificados](docs/verified-facts.md)).
>
> Lista el 2026-12-14: la fase 14, descubrimiento, junto con la F4 de TicketStudio. `GET /v1/events` lista los próximos eventos de una ciudad por una clave de ciudad normalizada y deja fuera los eventos que empezaron hace más de 3 horas, y `GET /v1/events/cities` cuenta las ciudades a la venta, con el centro de los pines de sus eventos. Un local y el local de un evento aceptan `coordinates` opcionales (C15), que se ponen en un borrador y quedan fijas al publicar, y también se guardan como GeoJSON. `GET /v1/events/near` (C14) lista los eventos publicados dentro de un radio alrededor de un punto, el más cercano primero y con su distancia en metros, desde un índice `2dsphere` con `$geoNear`. Las lecturas públicas (C12–C14 y el evento público) llevan `Cache-Control: public, max-age=0, s-maxage=60, stale-while-revalidate=300` y un `ETag`, y responden 304 a `If-None-Match`. `make load-discovery` las lee a 200 por segundo con un p95 bajo 6 ms, 4,6 ms la lectura por cercanía. TicketStudio construyó sobre ellas las listas por ciudad, el pin del local, cerca de mí y compartir (la imagen de vista previa de cada evento se dibuja en el BFF de TicketStudio a partir del evento público), y sus e2e pasaron contra este stack en cada slice ([verified-facts](docs/verified-facts.md)). Lo siguiente: la fase 15, referidos y descuentos, junto con la F5 de TicketStudio.
>
> Terminada el 2026-12-11 (checkpoint F3 de TicketStudio): la fase 12, venues e inventario mixto, construida junto con [TicketStudio](https://github.com/listerineh/ticketstudio). Su mitad de la boletería se cerró el 2026-12-09 con el checkpoint F2 de TicketStudio; la biblioteca de venues llegó con su estudio (F3) y está en uso desde el 2026-12-10, cuando el Estudio de TicketStudio empezó a guardar aquí los recintos y sus diseños; desde ese mismo día su asistente de eventos guarda aquí los borradores, que se completan paso a paso con la versión que leyó cada paso, y los negocios los publican desde ahí: un evento publicado conserva su diseño, sus precios y su límite, mientras su nombre, fecha y descripción siguen editables. Un recorrido con script, en el que un negocio nuevo publica un evento de dos bloques y luego un comprador paga un asiento, corre contra este stack en el e2e de TicketStudio. Para el checkpoint F3 de TicketStudio, una respuesta de refresh perdida ya no cierra la sesión de nadie en ninguna instancia ([ADR 0011](docs/adr/0011-a-lost-refresh-answer.md)), y `make load-studio` mide 50 negocios que renuevan su sesión y leen sus eventos (p95 bajo 20 ms, [verified-facts](docs/verified-facts.md)). Ya están: zonas de pie, límites de compra, órdenes desde un hold, la lista de órdenes del comprador, un canal público en vivo por evento que actualiza todos los mapas de asientos abiertos, la [arquitectura en C4](docs/architecture.md), un contrato HTTP que los dos repos prueban contra los mismos JSON Schemas, y [dashboards de Grafana y búsqueda en Jaeger](docs/observability.md) que funcionan de entrada. Lo siguiente en GCP: la fase 10, el primer apply. Ver el [roadmap](#roadmap).

## Arquitectura

```mermaid
flowchart LR
    client([Cliente])

    subgraph edge[Borde]
        gw[gateway<br/><sub>Go · rate limit · breakers · deadlines</sub>]
    end

    subgraph identity[Identidad]
        auth[auth<br/><sub>Go</sub>]
        authdb[(Postgres)]
        auth --- authdb
    end

    subgraph catalogpod[catálogo · mismo namespace de red]
        sc[sidecar<br/><sub>Go · :4000</sub>]
        cat[catalog<br/><sub>Node/TS · 127.0.0.1:3000</sub>]
        sc -->|loopback| cat
    end
    mongo[(API de MongoDB<br/><sub>catalog: eventos + outbox<br/>notifier: notificaciones, tickets</sub>)]
    cat --- mongo

    subgraph orderspod[orders · mismo namespace de red]
        osc[sidecar<br/><sub>Go · :4000</sub>]
        ord[orders<br/><sub>Python · FastAPI · 127.0.0.1:8083</sub>]
        osc -->|loopback| ord
    end
    orddb[(Postgres<br/><sub>orders + outbox</sub>)]
    ord --- orddb

    nats{{NATS JetStream}}

    subgraph inventorypod[inventario · mismo namespace de red]
        isc[sidecar<br/><sub>Go · :4000 HTTP · :4001 h2c</sub>]
        inv[inventory<br/><sub>Go · 127.0.0.1:8082 · gRPC :9090</sub>]
        isc -->|loopback| inv
    end
    invdb[(Postgres<br/><sub>seats, holds, inbox</sub>)]
    inv --- invdb

    subgraph promopod[promotions · mismo namespace de red]
        psc[sidecar<br/><sub>Go · :4000</sub>]
        promo[promotions<br/><sub>Go · 127.0.0.1:8085</sub>]
        psc -->|loopback| promo
    end
    promodb[(Postgres<br/><sub>published events, referral codes,<br/>visits, redemptions, paid orders</sub>)]
    promo --- promodb

    subgraph reportpod[reporting · mismo namespace de red]
        rsc[sidecar<br/><sub>Go · :4000</sub>]
        rep[reporting<br/><sub>Go · 127.0.0.1:8086</sub>]
        rsc -->|loopback| rep
    end
    repdb[(Postgres<br/><sub>message log, events, blocks,<br/>orders, failed payments</sub>)]
    rep --- repdb

    subgraph paypod[payments · namespace de red compartido]
        paysc[sidecar<br/><sub>Go · :4000</sub>]
        pay[payments<br/><sub>Python · 127.0.0.1:8084 · eventos, webhook</sub>]
        paysc -->|loopback| pay
    end
    paydb[(Postgres<br/><sub>pagos, inbox, outbox</sub>)]
    pay --- paydb
    psp[[tokens de prueba<br/><sub>paymentToken, para los tests e2e y de carga</sub>]]
    pay -.- psp
    pspbox[psp-sandbox<br/><sub>Go · :8090 · doble local del proveedor</sub>]
    pay -->|sesiones, reembolsos| pspbox
    pspbox -->|webhook firmado| gw
    gw -->|/v1/payments/webhooks| paysc

    subgraph notifierpod[notifier · namespace de red compartido]
        nsc[sidecar<br/><sub>Go · :4000</sub>]
        notif[notifier<br/><sub>Node/TS · WebSocket · 127.0.0.1:3001</sub>]
        nsc -->|loopback| notif
    end
    notif --- mongo

    subgraph obs[Observabilidad]
        otel[OTel Collector]
        jaeger[Jaeger]
        prom[Prometheus]
        graf[Grafana]
        otel --> jaeger & prom
        graf --> jaeger & prom
    end

    client -->|HTTPS| gw
    gw -->|/v1/events| sc
    gw -->|/v1/inventory| isc
    gw -->|/v1/business/events/*/referrals<br/>/v1/referrals| psc
    gw -->|/v1/business/events/*/sales<br/>/v1/admin/reports<br/>/v1/admin/audit/retries| rsc
    gw -->|/v1/orders| osc
    gw -->|/v1/notifications · WebSocket| nsc
    gw -->|/v1/auth, /.well-known| auth
    sc & isc & psc & rsc & osc & nsc & paysc -.->|JWKS, en caché| auth
    ord -.->|client_credentials| auth

    ord ==>|gRPC sobre h2c · token de servicio| isc
    ord ==>|/internal/referrals · token de servicio| psc
    cat ==>|relay del outbox| nats
    nats ==>|catalog.event.published| inv & promo & rep
    nats ==>|orders.order.paid · cancelled · expired| promo
    nats ==>|orders.order.paid · refunded<br/>orders.refund.requested<br/>payments.payment.failed · refunded<br/>refund_failed · attempt_refused| rep
    inv -.->|inventory.availability.changed · core NATS| nats
    nats -.->|inventory.availability.changed| notif
    ord ==>|relay del outbox| nats
    nats ==>|orders.order.placed · expired<br/>orders.refund.requested| pay
    pay ==>|relay del outbox| nats
    nats ==>|payments.payment.* · catalog.event.cancelled| ord
    nats ==>|orders.order.paid · cancelled · expired · refunded| notif

    gw & sc & cat & auth & inv & ord & pay & notif -.->|OTLP| otel
```

Las flechas gruesas son el flujo asíncrono. [docs/architecture.md](docs/architecture.md#architecture-in-c4) dibuja el sistema en C4: contexto, contenedores (con su equivalente en GCP), los componentes de orders y del notifier, y un hold seguido hasta "Paid". También explica cada componente, y los ADRs explican por qué.

### Una request de punta a punta

Crear un evento es hoy la ruta más protegida. El gateway rutea, el sidecar autoriza, y el servicio solo ve una identidad verificada.

```mermaid
sequenceDiagram
    autonumber
    actor C as Cliente
    participant G as gateway
    participant A as auth
    participant S as sidecar del catálogo
    participant K as catalog
    participant M as MongoDB

    C->>G: POST /v1/auth/token {email, password}
    G->>A: reenvía
    A-->>C: 200 {access_token (RS256, 15 min)}

    C->>G: POST /v1/events + token Bearer
    Note over G: traza nueva (el traceparent del cliente queda como link)<br/>borra X-User-*, pone X-Request-Id
    G->>S: reenvía con el traceparent del gateway
    Note over S: política: POST /v1/events = role:business<br/>verifica alg, kid, firma y luego iss/aud/exp
    alt sin token, falsificado, alterado o expirado
        S-->>C: 401 + WWW-Authenticate
    else token válido, rol incorrecto
        S-->>C: 403 insufficient_role
    else miembro de un negocio
        S->>K: X-User-Id, X-User-Roles, X-Business-Id (sin Authorization)
        K->>M: inserta el evento (createdBy = sub del token, de su negocio)
        K-->>C: 201 Created + Location, X-Trace-Id
    end
```

### Publicar un evento: el primer flujo asíncrono

Publicar tiene que cambiar el evento y anunciarlo **sin** una transacción distribuida. El catálogo escribe el cambio de estado y el mensaje en una sola transacción de MongoDB (outbox). El relay lo entrega al menos una vez. El inventario hace que el efecto ocurra una sola vez gracias a un inbox.

```mermaid
sequenceDiagram
    autonumber
    actor O as Organizador
    participant K as catalog
    participant M as MongoDB
    participant R as relay (en catalog)
    participant N as NATS JetStream
    participant I as inventory
    participant P as Postgres

    O->>K: POST /v1/events/{id}/publish (vía gateway + sidecar)
    K->>M: transacción: status=published Y fila en outbox (+ traceparent)
    K-->>O: 200 published
    R->>M: toma filas pendientes (findOneAndUpdate, lockedUntil)
    R->>N: publica catalog.event.published, Nats-Msg-Id = id del evento
    Note over N: un publish repetido dentro de 2 min se descarta (dedup capa 1)
    N-->>R: PubAck
    R->>M: marca enviado
    N->>I: entrega (al menos una vez)
    I->>P: transacción: INSERT inbox ON CONFLICT DO NOTHING
    alt ya estaba en el inbox (reentrega)
        I-->>N: ack, sin efecto (dedup capa 2)
    else nuevo
        I->>P: inserta todos los asientos, commit
        I-->>N: ack
    end
    Note over I: contrato roto → dlq.inventory.* (sin reintentos)<br/>error transitorio → reintento con backoff, DLQ tras 5 intentos
```

### Reservar asientos sin sobreventa

Un comprador *retiene* asientos por 10 minutos mientras paga. Una sola transacción de Postgres hace que el hold sea todo o nada. Bloquea los asientos en un orden fijo, así dos compradores no pueden caer en deadlock, y los toma con un único `UPDATE` condicional que solo coincide con asientos disponibles o holds vencidos. Reintentar con la misma `Idempotency-Key` devuelve el mismo hold. El [ADR 0005](docs/adr/0005-seat-holds-in-postgres.md) explica por qué todavía no hay Redis.

```mermaid
stateDiagram-v2
    direction LR
    [*] --> available: evento publicado
    available --> held: POST /v1/inventory/holds (todo o nada)
    held --> available: DELETE del hold · vence el TTL (se puede reclamar enseguida, luego se barre)
    held --> sold: ConfirmHold tras el pago (solo si el hold aún tiene todos sus asientos)
    sold --> [*]
```

### Colocar una orden: idempotente a través de una llamada gRPC

Orders e inventory no pueden compartir una transacción, así que cada paso es seguro de repetir. La clave del hold en inventory se deriva de la orden, por lo que cualquier reintento pide el **mismo** hold. El [ADR 0006](docs/adr/0006-orders-grpc-and-service-identity.md) tiene los detalles.

```mermaid
sequenceDiagram
    autonumber
    actor B as Comprador
    participant O as orders (FastAPI)
    participant A as auth
    participant S as sidecar de inventory (h2c)
    participant I as inventory (gRPC)
    participant N as NATS

    B->>O: POST /v1/orders + Idempotency-Key (vía gateway + sidecar de orders)
    O->>O: tx1: INSERT order(pending) ON CONFLICT (buyer, key) DO NOTHING
    O->>A: client_credentials (en caché, un solo refresco por ráfaga)
    O->>S: HoldSeats(idempotency_key = order-<id>), deadline 2 s
    Note over S: role:service, si no grpc-status 16 / 7
    S->>I: x-user-id = svc:orders
    alt asientos ocupados
        I-->>O: FAILED_PRECONDITION + PreconditionFailure
        O-->>B: 409 orden rechazada, unavailableSeats
    else retenidos
        I-->>O: Hold (asientos, precios, total)
        O->>O: tx2: UPDATE … WHERE status='pending' + fila en outbox
        O-->>B: 201 awaiting_payment (un reintento recibe 200, la misma orden)
        O-)N: el relay publica orders.order.placed
    end
```

### Pagar un hold que el comprador ya tiene (fase 12, C5)

Una tienda deja al comprador reservar primero, con cuenta regresiva, y pagar después. Entonces la orden no debe reservar de nuevo (el propio hold del comprador la bloquearía): `POST /v1/orders` acepta `{holdId, paymentToken}` en lugar de `{eventId, seatIds}`. Orders lee el hold por gRPC y escribe la orden ya esperando el pago, en una transacción con su fila de outbox. Un índice único parcial permite una sola orden abierta por hold, así que veinte tarjetas tocadas a la vez dan una orden. Una tarjeta rechazada cancela la orden pero le deja el hold al comprador, que puede probar otra tarjeta antes de que venza.

```mermaid
sequenceDiagram
    autonumber
    actor B as Comprador
    participant O as orders
    participant I as inventory (gRPC)
    participant N as NATS

    B->>O: POST /v1/orders {holdId, paymentToken} + Idempotency-Key
    O->>I: GetHold(holdId, comprador)
    alt de otro comprador o desconocido
        O-->>B: 404 hold_not_found
    else vencido, liberado o pagado
        O-->>B: 409 hold_expired / hold_not_active
    else retenido
        O->>O: una tx: INSERT orden(awaiting_payment, from_hold) + fila en outbox
        alt otra orden ya lo está pagando
            O-->>B: 409 order_in_progress (índice único)
        else
            O-->>B: 201 awaiting_payment
            O-)N: orders.order.placed → la saga de abajo
        end
    end
```

### El pago: una saga sobre eventos, con compensaciones

Después de la orden nada es síncrono. Orders, payments e inventory son dueños de su propio estado y se ponen de acuerdo con eventos y una llamada gRPC. Una orden de un hold puede pedir la página del proveedor (`checkout`, C27): `payments` abre ahí una sesión, la orden muestra el enlace solo a su comprador y el webhook firmado del proveedor cierra el pago. Cuando la orden vence, `payments` cierra esa página; a un comprador que pagó justo antes se le reembolsa. Si un webhook nunca llega, `payments` encuentra el pago preguntando al proveedor. Un token de prueba, en cambio, recibe respuesta al instante, solo donde `PAYMENTS_ALLOW_TOKENS` está activo (Compose y CI): `tok_ok` aprueba, `tok_declined` rechaza y `tok_flaky` falla dos veces y luego aprueba. Cada consumidor tiene inbox, outbox, reintentos con backoff y un subject de dead-letter. El [ADR 0007](docs/adr/0007-payment-saga-by-events.md) registra el diseño y lo que cuesta.

```mermaid
sequenceDiagram
    autonumber
    participant O as orders
    participant N as NATS
    participant P as payments
    participant X as proveedor
    participant I as inventory (gRPC)

    O-)N: orders.order.placed (outbox)
    N->>P: entrega (durable payments-charges)
    alt la página del proveedor (checkout, C27)
        P->>P: escribe el pago como pending
        P->>X: abre una sesión, clave de idempotencia = id del pago
        P-)N: payments.payment.action_required → orders guarda el enlace
        Note over X: el comprador paga allí, o sale y vuelve
        X->>P: webhook firmado (C28), reenviado hasta que se acepta
        P->>P: comprueba la firma y luego una tx: inbox + pending → succeeded + outbox
        P-)N: payments.payment.succeeded
    else un token de prueba
        P->>X: cobro, clave de idempotencia = id de la orden (fuera de la transacción)
        Note over P,X: tok_flaky da timeout dos veces: nak, se reentrega tras 1 s y luego 5 s
        P->>P: una tx: inbox + pago (UNIQUE order_id) + outbox
        P-)N: payments.payment.succeeded / failed
    end
    N->>O: entrega (durable orders-payments)
    Note over O: una tx con la fila de la orden bloqueada (SELECT … FOR UPDATE)
    alt succeeded
        O->>I: ConfirmHold
        alt los asientos siguen siendo nuestros
            I-->>O: ok → paid
        else el hold venció
            I-->>O: FAILED_PRECONDITION, GetHold dice expired
            O-)N: orders.refund.requested → refunding
            N->>P: reembolso (idempotente por id de pago)
            P-)N: payments.payment.refunded → orders: refunded
        end
    else failed
        O->>I: ReleaseHold → cancelled, asientos libres otra vez<br/>(una orden desde el hold del comprador lo conserva)
    end
    Note over O,N: Después, un admin cancela el evento (C23): catalog.event.cancelled
    loop cada orden pagada, por lotes
        O-)N: orders.refund.requested → refunding (una orden gratis: refunded de inmediato)
        N->>P: reembolso (idempotente por id de pago)
        P-)N: payments.payment.refunded → orders: refunded
    end
```

```mermaid
stateDiagram-v2
    direction LR
    [*] --> pending: POST /v1/orders
    pending --> rejected: asientos tomados
    pending --> awaiting_payment: asientos retenidos
    awaiting_payment --> paid: pago exitoso + ConfirmHold
    [*] --> awaiting_payment: POST /v1/orders con holdId (C5)
    awaiting_payment --> cancelled: pago fallido + ReleaseHold (se conserva si viene del hold del comprador)
    awaiting_payment --> expired: el hold venció (barrido, SKIP LOCKED) o evento cancelado
    awaiting_payment --> refunding: pago exitoso, hold ya perdido
    expired --> refunding: pago tardío exitoso
    paid --> refunding: evento cancelado (C23)
    paid --> refunded: evento cancelado, orden gratis
    refunding --> refunded: payments.payment.refunded
    paid --> [*]
    cancelled --> [*]
    refunded --> [*]
    rejected --> [*]
```

### Negocios y sesiones que se renuevan (fase 11)

Un admin crea un negocio y su primer miembro en una sola llamada (`POST /v1/admin/businesses`), y lista todos los negocios, del más nuevo al más viejo y por páginas, cada uno con su primer miembro (`GET /v1/admin/businesses`, C20). `GET /v1/admin/audit/businesses` dice qué admin creó cada uno (C24). El token del miembro lleva `business` y un claim `business_id`; el sidecar lo reenvía como `X-Business-Id`, y catalog deja que solo los miembros de ese negocio publiquen sus eventos. Un miembro lista los eventos de su negocio, borradores incluidos y del más nuevo al más viejo, con `GET /v1/business/events`; las lecturas públicas (`GET /v1/events…`) muestran solo eventos publicados, así que un borrador da 404 hasta que se publica. Un borrador puede empezar solo con sus datos: el miembro lo lee con `GET /v1/business/events/{id}` y lo completa con `PATCH /v1/events/{id}`, un merge patch que lleva la `version` que leyó (una desactualizada da 409 `version_conflict`). Ya publicado, solo cambian el nombre, la fecha y la descripción; un patch del local, el diseño o el límite da 409 `event_not_draft`, porque el inventario se hizo con ellos; publicar responde 422 `event_incomplete` y nombra lo que falta: local, diseño, precios o límite. Un negocio también guarda una biblioteca de locales (`/v1/business/venues`): locales con diseños guardados, bloques sin precios, y cada guardado lleva la versión que leyó, así que uno desactualizado da 409; el local de otro negocio da 404. Los tokens de acceso siguen durando 15 minutos. El login también devuelve un refresh token, que auth cambia por un par nuevo una vez y solo una:

```mermaid
sequenceDiagram
    autonumber
    participant B as BFF o cliente
    participant A as auth
    B->>A: POST /v1/auth/refresh (token r1)
    A-->>B: token de acceso nuevo + r2 (r1 gastado)
    B->>A: r1 otra vez, dentro de 5 s (una petición que compite)
    A-->>B: el mismo r2, no un tercer token
    B->>A: r1 otra vez, más tarde
    A-->>B: 401 invalid_refresh, y se revoca toda la familia
```

De los refresh tokens solo se guardan hashes SHA-256, y el sucesor se deriva del token gastado, así que una repetición dentro de la ventana de gracia recibe la misma respuesta. Más tarde, un token gastado vuelve a recibir esa respuesta mientras su sucesor no se haya usado nunca (el cliente perdió la respuesta en el camino); una vez usado el sucesor, revoca la familia. El [ADR 0010](docs/adr/0010-business-accounts-and-refresh-tokens.md) y el [ADR 0011](docs/adr/0011-a-lost-refresh-answer.md) tienen los trade-offs.

### Avisarle al comprador: notificaciones por WebSocket

Cada estado final de una orden es un evento. El notifier lo guarda una sola vez (el `_id` de la notificación es el id del evento) y lo reparte por NATS core, así que la réplica que tenga el socket del comprador es la que lo empuja. Los navegadores no pueden mandar `Authorization` en el upgrade de un WebSocket, así que primero una petición autenticada cambia el token por un **ticket de un solo uso que dura 30 segundos**, y el JWT nunca aparece en una URL. El [ADR 0008](docs/adr/0008-notifier-and-gateway-resilience.md) tiene los detalles.

```mermaid
sequenceDiagram
    autonumber
    actor B as Comprador
    participant G as gateway
    participant S as sidecar del notifier
    participant N as notifier
    participant M as MongoDB
    participant Q as NATS

    B->>G: POST /v1/notifications/ws-ticket + Bearer token
    G->>S: reenvía
    Note over S: role:buyer, JWT verificado
    S->>N: X-User-Id
    N->>M: guarda sha256(ticket), vence en 30 s
    N-->>B: 201 {ticket}
    B->>G: GET /v1/notifications/ws?ticket=… (Upgrade: websocket)
    G->>S: reenvía (los upgrades no tienen deadline)
    Note over S: ruta pública: el ticket es la credencial
    S->>N: petición de upgrade
    N->>M: findOneAndDelete(ticket, sin vencer)
    alt falta, venció o ya se usó
        N-->>B: 401, sin upgrade
    else válido
        N-->>B: 101 Switching Protocols, luego {"type":"ready"}
    end
    Q->>N: orders.order.paid (consumidor durable, inbox = _id)
    N->>M: inserta la notificación una vez
    N-)Q: notifier.live.<comprador> (reparto por NATS core)
    Q-)N: todas las réplicas lo reciben
    N-->>B: {"type":"notification","notification":{"kind":"paid",…}}
```

**Mapa de asientos en vivo.** La página de un evento también abre `GET /v1/notifications/events/{eventId}/ws`, sin token ni ticket: el canal es público y de solo lectura. Inventory numera cada cambio confirmado a los asientos y zonas de un evento (`seq`) y lo publica después del commit; el notifier lo manda a todas las páginas de ese evento. Una página lee `GET /v1/inventory/events/{id}/availability`, que responde el `seq` que incluye su estado, y luego aplica los cambios numerados justo después; un hueco significa un mensaje perdido, y la página vuelve a leer la disponibilidad. El gateway nombra al cliente en `X-Client-Ip` (descarta el que mande el cliente), y el notifier permite 4 canales por cliente y evento y 10.000 por instancia; los que sobran reciben 429 antes del upgrade.

### Aguantar una venta flash

El gateway rechaza lo que no puede atender antes de que cueste algo más abajo. Después deja de mandar tráfico a un servicio que está fallando y le da a cada petición un deadline que el resto del camino respeta.

```mermaid
flowchart LR
    req([petición]) --> rl{rate limit<br/><sub>token bucket por IP<br/>escrituras estricto, lecturas holgado,<br/>visitas de referidos y<br/>webhooks de pago aparte</sub>}
    rl -->|sin presupuesto| r429[429 + Retry-After]
    rl -->|ok| dl[deadline<br/><sub>X-Request-Deadline = ahora + 10 s</sub>]
    dl --> cb{circuit breaker<br/><sub>por upstream</sub>}
    cb -->|abierto| r503[503 al instante + Retry-After]
    cb -->|cerrado o prueba| sc[sidecar<br/><sub>504 si el deadline ya pasó</sub>]
    sc --> svc[servicio<br/><sub>orders: timeout gRPC = mín 2 s, lo que queda</sub>]
```

```mermaid
stateDiagram-v2
    direction LR
    [*] --> cerrado
    cerrado --> abierto: ≥ 50% de ≥ 20 llamadas fallaron en 10 s (5xx, timeout, conexión)
    abierto --> semiabierto: a los 5 s
    semiabierto --> cerrado: la única prueba sale bien
    semiabierto --> abierto: la prueba falla
```

**Medido con k6** (`make load`, una laptop, rate limit apagado y todo lo demás como en producción):

| Escenario | Resultado |
|---|---|
| Venta flash: 500 compradores a la vez sobre 100 asientos | exactamente 100 holds, 400 conflictos y nada más |
| 200 holds/s durante 60 s | p99 del hold **3,59 ms**, 0 errores |
| Rampa hasta 600 holds/s | sostenida, 0 peticiones fallidas de 109.497 |

A unos 400 holds/s el contenedor más ocupado era el sidecar verificando JWTs (26% de CPU), no Postgres (21%). Por eso, según el [ADR 0005](docs/adr/0005-seat-holds-in-postgres.md), **no hay Redis** delante de los holds.

### En GCP: escala a cero, unos $0,12 al mes

[`infra/terraform`](infra/terraform/) describe el mismo sistema en GCP, dimensionado para los free tiers ([ADR 0009](docs/adr/0009-gcp-cloud-run-and-pubsub.md)). Está escrito y probado con providers simulados en CI; todavía no se ha aplicado.

```mermaid
flowchart LR
    user([comprador]) -->|HTTPS| gw[gateway<br/><sub>Cloud Run, el único servicio público</sub>]
    subgraph run[Cloud Run · ingress interno · escala a cero]
        auth[auth]
        cat[catalog + sidecar]
        inv[inventory + sidecar<br/><sub>HTTP + gRPC en un puerto h2c</sub>]
        ord[orders + sidecar]
        pay[payments + sidecar]
        notif[notifier + sidecar<br/><sub>una instancia</sub>]
    end
    gw --> auth & cat & inv & ord & notif
    ord -->|gRPC, TLS| inv
    ord -->|HTTP| cat
    subgraph vpc[VPC · Direct VPC egress, sin NAT]
        vm[(Postgres en la e2-micro gratis<br/><sub>sin IP pública</sub>)]
    end
    auth & inv & ord & pay -->|5432| vm
    cat & notif -->|MONGODB-OIDC| fs[(Firestore Enterprise<br/><sub>compatible con MongoDB</sub>)]
    cat & ord & pay -.->|publican| ps{{Pub/Sub<br/><sub>catalog · orders · payments</sub>}}
    ps -.->|push, OIDC| inv & ord & pay & notif
    sch[Cloud Scheduler<br/><sub>3 jobs gratis</sub>] -.->|POST /internal/tick| ord & cat & pay
    vm -->|pg_dumpall cada noche| gcs[(Cloud Storage)]
```

En local el transporte es NATS; en GCP cada servicio corre con `*_BUS=pubsub`. Nada corre entre requests: Pub/Sub empuja cada evento, el outbox se vacía antes de responder y Cloud Scheduler dispara el trabajo periódico.

```mermaid
sequenceDiagram
    participant ps as Pub/Sub
    participant sc as sidecar
    participant svc as servicio
    ps->>sc: POST /internal/pubsub/{suscripción}<br/>token OIDC de la cuenta invoker
    sc->>sc: ¿firma de Google, audience = este servicio, email permitido?
    sc->>svc: reenvía (X-User-Id google:{email})
    svc->>svc: inbox + efecto en una transacción
    alt procesado, o un duplicado
        svc-->>ps: 204
    else falla transitoria
        svc-->>ps: 503 → reintento con backoff de 1 a 30 s
    else mensaje envenenado
        svc-->>ps: 422 → tras 5 intentos, topic de dead-letter
    end
```

| Pieza | Free tier en el que cabe | Esperado |
|---|---|---|
| Cloud Run, 7 servicios (1 vCPU por instancia, app + sidecar) | 180k vCPU-s, 360k GiB-s, 2M requests al mes | $0 |
| Postgres en una `e2-micro`, 20 GB de disco estándar | 1 VM, 30 GB-mes | $0 |
| Pub/Sub · Cloud Scheduler (3 jobs) · Cloud Storage | 10 GiB al mes · 3 jobs · 5 GB-mes | $0 |
| Firestore Enterprise | 1 GiB, 50k lecturas, 40k escrituras al día | ≈ $0 (borrados por TTL: centavos) |
| Secret Manager, 8 versiones | 6 versiones | ≈ $0,12 |

Las validaciones de Terraform rechazan una región de pago, un disco que pase los 30 GB gratis y un cuarto job de Scheduler. Ninguna contraseña llega al state: los secretos se escriben con `secret_data_wo` a partir de valores efímeros.

## Qué contiene

| Componente | Lenguaje | Store | Responsabilidades | Estado |
|---|---|---|---|---|
| [`gateway`](gateway/) | Go (stdlib) | ninguno | Ruteo por prefijo (un segmento `*` acepta cualquier segmento de la ruta), request IDs, límite de body, readiness que agrega la de los upstreams, drain ordenado; rate limit por IP, un circuit breaker por upstream y deadlines por petición. Inicia sus propias trazas como raíz pública. | listo |
| [`identity`](identity/) · auth | Go | Postgres | Registro, contraseñas argon2id, tokens RS256, JWKS, discovery OIDC, rotación de llaves. Roles `buyer`, `business`, `admin`; negocios creados por un admin, con una fila de auditoría de quién lo hizo; refresh tokens que rotan y detectan reúso (fase 11) | listo |
| [`identity`](identity/) · sidecar | Go | caché de JWKS | Política por ruta que niega por defecto, verificación de token y rol, headers de identidad confiables (incluido el negocio de quien llama) | listo |
| [`catalog`](catalog/) | Node 22 · TypeScript · Fastify | API de MongoDB | Eventos y layout del mapa de asientos, la biblioteca de locales de cada negocio, paginación por cursor. Publicar escribe en un outbox transaccional, y un relay lo envía a NATS. | listo |
| [`inventory`](inventory/) | Go | Postgres | Crea los asientos a partir de `catalog.event.published` (inbox, DLQ). API de disponibilidad. Holds de asientos: atómicos, idempotentes, con TTL y barrido. gRPC `Hold/Confirm/Release/Get` para servicios. | listo |
| [`promotions`](promotions/) | Go | Postgres | Los códigos de referido de un negocio en sus eventos publicados (C16): únicos en toda la plataforma, con descuento fijo o porcentual y un tope opcional. Un enlace abierto (C17, público) responde el evento del código y cuenta una visita por visitante y día. Sabe de qué negocio es cada evento y su slug por `catalog.event.published`. Un canje reserva las entradas de una orden contra el tope, todo o nada, y una orden cancelada o expirada las devuelve (C18). Cuenta una vez cada orden pagada con código y responde los resultados por código, con como mucho 100 códigos por evento (C19). | listo |
| [`reporting`](reporting/) | Go | Postgres | Lo que vende la plataforma, contado a partir de los mensajes de catalog, orders y payments ([ADR 0015](docs/adr/0015-reporting-service.md)). Guarda su propio registro de esos mensajes, sin el id del comprador, cuenta cada uno una sola vez en el orden en que lleguen y puede volver a contar el registro entero (`reporting rebuild`). Solo escucha: ningún servicio lo espera. Los admins leen los ingresos por día o por negocio, y cada negocio las ventas de su evento por bloque. También lista lo que salió mal en cualquier servicio (pagos rechazados, reembolsos sin terminar, mensajes muertos), y un admin puede reenviar un mensaje muerto una vez, con un motivo que guarda el registro de auditoría. | listo |
| [`orders`](orders/) | Python 3.12 · FastAPI · SQLAlchemy 2 | Postgres | Colocación idempotente de órdenes (`Idempotency-Key`) sobre holds por gRPC, token de servicio, outbox → NATS. La saga de pagos: confirmar, liberar, reembolsar, expirar. Órdenes desde el hold del propio comprador (C5, fase 12). Las órdenes del comprador, de la más nueva a la más vieja, con un cursor keyset opaco (`GET /v1/orders`, C6). Una orden con precio de código de referido: una cotización, un precio congelado, órdenes gratis pagadas sin pago (C18, fase 15, en curso). Cuando se cancela un evento, reembolsa una vez cada orden pagada y da los conteos a los admins (C23, fase 13). | listo |
| [`payments`](payments/) | Python 3.12 · FastAPI · SQLAlchemy 2 | Postgres | Cobros y reembolsos a partir de eventos de órdenes, idempotentes por orden y por pago. Dos adaptadores detrás de un puerto ([ADR 0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md)): la página alojada de Stripe en modo de prueba, con webhook firmado, y tokens de prueba para los tests e2e y de carga. | listo |
| [`psp-sandbox`](psp-sandbox/) | Go (stdlib) | ninguno | Solo en local y CI, nunca se despliega: hace de proveedor de pagos ([ADR 0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md)). Las llamadas de Stripe que hace `payments`, una página de pago en `localhost:8090` y webhooks firmados con reintentos. | listo |
| [`notifier`](notifier/) | Node 22 · TypeScript · Fastify | API de MongoDB | El resultado de cada orden al comprador por WebSocket (ticket de un solo uso), API de historial, reparto entre réplicas por NATS core. | listo |
| [`infra/terraform`](infra/terraform/) | Terraform | state en GCS | GCP: red, VM con Postgres, siete servicios en Cloud Run con sidecars, ruteo de Pub/Sub, Scheduler, Firestore, secretos. `terraform test` con providers simulados. | escrito, sin aplicar |

## Prácticas de ingeniería

- **Zero trust entre servicios.**
  - Cada servicio escucha en loopback detrás de un sidecar de auth.
  - Los headers de identidad los pone solo el sidecar, y solo después de verificar el token.
  - Ver el [ADR 0004](docs/adr/0004-auth-tokens-and-sidecar.md).
- **Seguridad probada contra ataques conocidos:**
  - `alg=none`;
  - confusión de algoritmo HS256/RS256;
  - payload alterado después de firmar;
  - una llave ajena que reclama nuestro `kid`;
  - headers `X-User-*` falsificados;
  - enumeración de usuarios por el tiempo de respuesta del login.
- **Sin sobreventa, probado con tests.**
  - 200 compradores simultáneos por un asiento → exactamente 1 hold.
  - 50 compradores con sets de asientos que se solapan → ningún asiento en dos holds y sin deadlocks, verificado con una consulta invariante.
  - 20 compradores reales a través del gateway → un 201 y diecinueve 409.
- **Idempotencia de punta a punta, entre servicios.**
  - 50 checkouts idénticos simultáneos → una orden y un evento (integración).
  - 20 a través de todo el stack → una orden y un asiento retenido (e2e).
  - Una caída entre la base de datos y la llamada gRPC reanuda la misma orden con el mismo hold.
- **Una saga con compensaciones, no una transacción distribuida.**
  - Payments cobra fuera de su transacción y registra el resultado con inbox: 50 entregas simultáneas hacen un solo pago.
  - Orders aplica cada evento de pago en una transacción con la fila de la orden bloqueada: 20 entregas simultáneas confirman una vez, y el barrido de expiración (`SKIP LOCKED`) nunca compite con un pago.
  - El dinero cobrado por asientos perdidos, o por un evento cancelado después, se reembolsa con `orders.refund.requested`.
  - Un comprador paga en la página del proveedor: al webhook se le cree solo después de comprobar su firma y su antigüedad, y 20 a la vez hacen un solo pago ([ADR 0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md)).
  - El e2e cubre la página del proveedor, aprobado, rechazado, sin token y proveedor inestable ([ADR 0007](docs/adr/0007-payment-saga-by-events.md)).
- **Aguantar la carga.**
  - Rate limit por IP (presupuestos separados para escrituras, lecturas, visitas de referidos, que llegan todas desde el BFF de TicketStudio, y webhooks del proveedor de pagos), un circuit breaker por upstream que deja de llamar a un servicio que falla, y un deadline que respetan el sidecar y orders.
  - k6 sobre los holds: 500 compradores sobre 100 asientos → exactamente 100 holds; 200 holds/s con p99 de 3,59 ms; 600 holds/s sostenidos ([ADR 0008](docs/adr/0008-notifier-and-gateway-resilience.md), [ADR 0005](docs/adr/0005-seat-holds-in-postgres.md)).
- **Entrega al menos una vez, efectos una sola vez.**
  - Outbox transaccional en el productor.
  - Dos capas de deduplicación: el `Nats-Msg-Id` de JetStream, y un inbox en el consumidor escrito en la misma transacción que el efecto.
  - Los mensajes envenenados van al DLQ.
  - Probado entregando un mensaje dos veces, y diez veces a la vez ([ADR 0002](docs/adr/0002-message-broker-nats-jetstream.md)).
- **Contratos entre servicios.** [`contracts/`](contracts/) guarda JSON Schemas versionados. El productor valida lo que emite, y el consumidor valida el ejemplo compartido y sus propios fixtures.
- **Contratos con el frontend.** [`contracts/http/`](contracts/http/) guarda lo que lee TicketStudio, exportado desde sus esquemas zod. Cada servicio valida sus respuestas contra estos archivos, el e2e valida cada respuesta real a través del gateway, y CI rechaza una edición de v1 que no sea compatible hacia atrás.
- **Observabilidad desde el día uno.**
  - Trazas OpenTelemetry y métricas RED en cada servicio; los logs llevan `trace_id`.
  - El e2e verifica que una sola traza cubre gateway → sidecar → catálogo → MongoDB, y que la traza de un checkout cruza orders → inventory gRPC → NATS → payments → NATS → orders.
- **Tests en todos los niveles, contra dependencias reales.** CI corre Postgres y MongoDB reales y **falla si un test de integración o e2e se salta**. El e2e recorre todo el stack de Compose solo a través del gateway.
- **Operabilidad.**
  - La configuración es env 12-factor, validada al arrancar, y reporta todos los errores juntos.
  - `/healthz` y `/readyz` son endpoints separados.
  - Con SIGTERM, la readiness falla primero, luego el servicio espera un tiempo de drain y después terminan las requests en curso.
- **Contenedores** ([ADR 0012](docs/adr/0012-container-images-smaller-faster-hardened.md), números en [verified-facts](docs/verified-facts.md)):
  - builds multi-stage, imágenes base fijadas por digest; Go y Node sobre distroless Debian 13, Python sobre una imagen slim parchada al construir (sin pip), con las extensiones compiladas recortadas y las capas aplanadas;
  - cada servicio corre sin root, con el sistema de archivos raíz de solo lectura, sin capabilities de Linux y con `no-new-privileges`;
  - las siete imágenes pesan un 7,9% menos descomprimidas que antes del ADR 0012 (Python entre −17% y −19%); un cambio de una línea se reconstruye en menos de 5 s;
  - CI guarda una caché de capas por servicio: construir y arrancar toma 80 s con caché, contra 169 s antes.
- **Cadena de suministro:**
  - `govulncheck`, `npm audit` y `pip-audit` (sobre un export del lock con hashes) corren en CI;
  - Trivy escanea todas las imágenes (diez con psp-sandbox) y sus Dockerfiles en CI y falla ante cualquier HIGH o CRITICAL con arreglo; se guarda un SBOM CycloneDX por imagen como artefacto;
  - Dependabot propone cada semana parches de las imágenes base, de Compose y de las acciones de CI, tras 14 días de espera;
  - los lockfiles se verifican;
  - las llaves de firma viven en volúmenes o Secret Manager, nunca en el repo.
- **El costo es un requisito:** en local solo se usa software open source, y el despliegue en GCP cabe en los free tiers, unos $0,12 al mes ([ADR 0001](docs/adr/0001-document-store-mongodb-api-on-firestore.md), [ADR 0003](docs/adr/0003-observability-backends-at-zero-cost.md), [ADR 0009](docs/adr/0009-gcp-cloud-run-and-pubsub.md)).
- **Infraestructura como código, revisada como código.** El CI corre `terraform fmt`, `validate`, tflint, trivy (0 hallazgos; cada excepción dice su razón de costo) y `terraform test` con providers simulados. Las contraseñas y claves nunca llegan al state de Terraform.
- **Conventional Commits**, validados con commitlint en local y en CI.
- **Solo números medidos.** [docs/verified-facts.md](docs/verified-facts.md) registra cada resultado con el comando que lo produjo y sus condiciones.

## Inicio rápido

Requiere Docker, Go 1.27.5 o posterior y Node 22.

```bash
git clone https://github.com/listerineh/ticketmesh && cd ticketmesh
git config core.hooksPath .githooks   # validación de mensajes de commit
make up                               # todo el stack, healthy
make e2e                              # suite e2e a través del gateway
```

Pruébalo:

```bash
# Una lectura pública
curl -s localhost:8080/v1/events | jq

# Login como el organizador local, miembro de un negocio de muestra (credenciales de prueba que crea compose)
TOKEN=$(curl -s localhost:8080/v1/auth/token \
  -d '{"email":"organizer@ticketmesh.test","password":"local-organizer-pass"}' | jq -r .access_token)

# Crear un evento; la respuesta trae X-Trace-Id
curl -si localhost:8080/v1/events -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d '{
  "slug":"demo-night","name":"Demo Night","venue":{"name":"Teatro Sucre","city":"Quito"},
  "startsAt":"2027-06-01T20:00:00-05:00","currency":"USD",
  "seatMap":{"sections":[{"id":"platea","name":"Platea","priceCents":5000,"rows":[{"label":"A","seats":20}]}]}}'
```

Crea un negocio como el admin local; su miembro entra luego con el rol `business` y el claim `business_id`:

```bash
ADMIN=$(curl -s localhost:8080/v1/auth/token \
  -d '{"email":"admin@ticketmesh.test","password":"local-admin-password"}' | jq -r .access_token)
curl -s localhost:8080/v1/admin/businesses -H "Authorization: Bearer $ADMIN" -d '{
  "name":"Demo productions","member":{"email":"owner@ticketmesh.test","password":"a-long-member-password"}}' | jq
```

Después abre la traza en **Jaeger**, en <http://localhost:16686>. **Prometheus** está en <http://localhost:9090> y **Grafana** en <http://localhost:3000>, con dos dashboards en la carpeta *ticketmesh*: *Services* (tasa, errores y latencia por servicio y ruta, trazas recientes) y *Saga and events* (ack, retry y poison de cada consumidor). Todas las UIs escuchan solo en `127.0.0.1`. [docs/observability.md](docs/observability.md) explica cómo leerlos, y trae consultas PromQL listas para pegar y cómo ir del `X-Trace-Id` de una petición a su traza.

### Targets de make

| Target | Qué hace |
|---|---|
| `make up` / `make down` | Levanta el stack y espera a que esté healthy / lo baja y borra sus volúmenes |
| `make e2e` | Levanta el stack y corre el e2e a través del gateway |
| `make test` | Tests unitarios de todos los servicios |
| `make test-identity-it` | Integración de identity con un Postgres desechable |
| `make test-inventory-it` | Integración de inventario con Postgres y NATS JetStream desechables |
| `make test-promotions-it` | Integración de promotions con un Postgres desechable |
| `make test-reporting-it` | Integración de reporting con un Postgres y un NATS JetStream desechables |
| `make test-orders-it` | Tests de orders (unitarios, integración, saga, gRPC real) con un Postgres desechable |
| `make test-payments-it` | Tests de payments (unitarios, contrato, integración) con un Postgres desechable |
| `make test-psp-sandbox` | El doble local del proveedor de pagos: tests unitarios con `-race` |
| `make test-notifier-it` | Tests del notifier (unitarios, contrato, WebSockets reales, MongoDB) con un MongoDB desechable |
| `make load` | Prueba de carga con k6 sobre los holds; resultados en `load/results/` |
| `make load-orders` | Prueba de carga con k6 de la lista de órdenes del comprador (`GET /v1/orders`, primera página); resultados en `load/results/` |
| `make load-studio` | Prueba de carga con k6 de las lecturas del Estudio: 50 negocios renuevan su sesión y leen su primera página de eventos durante 60 s; resultados en `load/results/` |
| `make load-discovery` | Prueba de carga con k6 de las lecturas de descubrimiento de la boletería: 300 eventos en 10 ciudades y luego 200 lecturas públicas por segundo durante 60 s (eventos por ciudad, eventos de todas las ciudades, ciudades a la venta, eventos cerca de un punto); resultados en `load/results/` |
| `make load-live` | Prueba de carga con k6 del canal en vivo de un evento: 500 sockets anónimos mientras un comprador retiene y libera 10 veces por segundo; resultados en `load/results/` |
| `make gen-python` | Regenera los stubs gRPC de Python (Go: `buf generate`) |
| `make test-catalog-it` | Integración del catálogo con un MongoDB desechable |
| `make rotate-keys` | Agrega una llave de firma nueva; los tokens firmados con la anterior siguen siendo válidos |
| `make logs` | Sigue los logs de la aplicación |
| `make image-report` | Tiempos de build (en frío, en caliente, con un cambio de una línea) y el tamaño de cada imagen, comprimida y descomprimida |
| `make scan-images` | Trivy sobre los Dockerfiles y sobre las imágenes que construyó `make up` (fallan los HIGH y CRITICAL con arreglo); SBOMs en `sbom/` |
| `make tf-init` / `make tf-check` | Instala los providers de Terraform / fmt, validate, tflint, trivy y `terraform test` con mocks (sin acceso a GCP) |

## Estructura del repo

```
gateway/      proxy de borde en Go
identity/     servicio auth + sidecar en Go (un módulo, dos binarios)
catalog/      servicio de eventos en Node/TS + relay del outbox
inventory/    inventario de asientos en Go: consumidor NATS con inbox, holds por HTTP y gRPC
promotions/   códigos de referido, visitas, canjes y resultados en Go (C16–C19): consumidor NATS de eventos publicados y de órdenes
reporting/    ventas y problemas para admins y negocios en Go: un registro de mensajes y los números contados a partir de él
orders/       servicio de órdenes en Python (FastAPI, uv): colocación idempotente, saga de pagos, outbox
payments/     servicio de pagos en Python (uv): puerto de proveedor (Stripe en modo de prueba, tokens de prueba), webhook firmado, inbox, outbox
psp-sandbox/  doble en Go del proveedor de pagos (llamadas, página y webhooks de Stripe), solo local y CI
notifier/     notificaciones en Node/TS: consumidor de JetStream, WebSocket con tickets de un solo uso
load/         prueba de carga k6 de los holds y su override de Compose
contracts/    schemas de eventos versionados, y el contrato HTTP que lee TicketStudio
e2e/          suite e2e en Go, habla solo con el gateway
observability/  collector, Prometheus, datasources y dashboards de Grafana
infra/terraform/  GCP: bootstrap (bucket del state), prod, módulos network · data · service · messaging
docs/         spec, arquitectura, plan, ADRs, hechos verificados
```

## Roadmap

| Fase | Slice | Estado |
|---|---|---|
| 0 | Base: spec, arquitectura, plan, Conventional Commits | ✅ |
| 1 | Gateway + catálogo sobre MongoDB, Compose, CI | ✅ |
| 2 | Observabilidad: OpenTelemetry, Jaeger, Prometheus, Grafana | ✅ |
| 3 | Servicio de auth + sidecar: JWT RS256, JWKS, rotación de llaves | ✅ |
| 4 | NATS JetStream, outbox del catálogo, consumidor idempotente en inventario | ✅ |
| 5 | Holds de asientos en Postgres, prueba de no sobreventa | ✅ |
| 6 | Órdenes (FastAPI) con claves de idempotencia, holds por gRPC, tokens de servicio | ✅ |
| 7 | Pagos + saga con compensaciones | ✅ |
| 8 | Notifier (WebSocket), rate limiting, circuit breaker, deadlines, pruebas de carga | ✅ |
| 9 | GCP en Terraform: Cloud Run a cero, push de Pub/Sub, Postgres en la VM gratis, Firestore; `terraform test` en CI | ✅ escrito y probado con mocks |
| 10 | Primer apply: build de imágenes en CI (Workload Identity Federation), `plan` en CI, un e2e con el emulador de Pub/Sub, telemetría en GCP | 🚧 siguiente |
| 11 | Cuentas y roles: comprador, negocio, admin; cuentas de negocio creadas por un admin; refresh tokens; verificación de email más adelante | ✅ ADR 0010, negocios y el endpoint de admin, refresh tokens, eventos de cada negocio; la verificación de email, después de v1 |
| 12 | Venues e inventario mixto: una biblioteca de venues reutilizables, bloques con asientos y zonas de pie, límites de compra elegidos por evento (hasta N por orden, o uno por cuenta; aplicados en la reserva), cambios de asientos en vivo | ✅ terminada (checkpoint F3 de TicketStudio, 2026-12-11): layout v2, evento por slug, disponibilidad por asiento, holds activos del comprador, órdenes desde un hold, lugares de pie en los holds y las órdenes, límites de compra en el hold, la lista de órdenes del comprador, cambios de asientos en vivo por un canal público por evento, la biblioteca de venues de cada negocio con guardados versionados, borradores de eventos que se completan paso a paso (`PATCH` con versión; publicar rechaza uno incompleto con 422), el nombre, la fecha y la descripción de un evento publicado editables con su versión |
| 13 | Ciclo de vida del evento y controles de admin: volver a borrador, cancelar con reembolsos, registro de auditoría | ✅ lista (F6 de TicketStudio, 2026-12-23): slice (a), todos los negocios para los admins (C20), listo el 2026-12-21; slice (b), volver a borrador y el registro de auditoría (C21, C22, C24, [ADR 0014](docs/adr/0014-unpublish-and-the-audit-log.md)), listo el 2026-12-22, con cada orden guardando una copia de su evento; slice (c), cancelar con reembolsos (C23, C25), listo el 2026-12-22: un admin cancela un evento de forma definitiva, `inventory` lo cierra y `orders` reembolsa cada orden pagada con el motivo del admin; la fila de auditoría de cada negocio nuevo llegó con la fase 16 |
| 14 | Descubrimiento: por ciudad y por distancia, datos públicos del evento cacheados en el borde | ✅ lista (F4 de TicketStudio, 2026-12-14): listas por ciudad y ciudades a la venta, un pin en locales y eventos (C15), cerca de un punto (C14), cabeceras de caché con ETag en las lecturas públicas; p95 bajo 6 ms a 200 lecturas/s |
| 15 | Referidos y descuentos, fijos o porcentuales, incluidas entradas gratis (servicio nuevo `promotions`) | ✅ lista (F5 de TicketStudio, 2026-12-16): códigos por evento (C16), las visitas del enlace (C17), el descuento que pone `orders`, con órdenes gratis (C18), resultados por código (C19); [ADR 0013](docs/adr/0013-promotions-service.md) |
| 16 | Reportería: ventas, ocupación, referidos, ingresos de la plataforma (servicio nuevo `reporting`) | ✅ lista (F6 de TicketStudio, 2026-12-23): un servicio que guarda los mensajes y los cuenta ([ADR 0015](docs/adr/0015-reporting-service.md)) responde ventas, ingresos y problemas, con el reintento de un mensaje muerto; TicketStudio tiene sus páginas |
| 17 | Una pasarela de pagos real (checkout alojado, webhooks firmados, 3-D Secure) detrás de un puerto de proveedor | 🚧 en curso con F7 de TicketStudio: Stripe en modo de prueba; una orden ya se puede pagar en la página del proveedor con el doble local ([ADR 0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md)); slice (a), pagar allí y volver, listo el 2026-12-23 con el checkout de TicketStudio; el slice (b), los webhooks que se repiten, mienten o nunca llegan, y el slice (c), los reembolsos que esperan o fallan y las tarjetas rechazadas, listos el mismo día; siguen la corrida contra Stripe y la conexión para GCP |
| 18 | Modelo de datos y analítica: contratos de datos, modelo dimensional, DuckDB / BigQuery, reglas de datos personales | 🗓 planificada |
| 19 | Entradas y transferencia: una orden pagada emite entradas de una cuenta; un comprador entrega una entrada a otra cuenta | 🗓 planificada |

Plan completo: [docs/plan.md](docs/plan.md).

## Documentación

- [Spec](docs/spec.md): objetivos, flujos, requisitos no funcionales
- [Arquitectura](docs/architecture.md): vistas C4, servicios, datos, comunicación, estrategia de tests
- [Plan](docs/plan.md): fases como slices verticales
- [Decisiones (ADRs)](docs/adr/):
  - [0001](docs/adr/0001-document-store-mongodb-api-on-firestore.md) API de MongoDB sobre Firestore, elegida por costo;
  - [0002](docs/adr/0002-message-broker-nats-jetstream.md) NATS JetStream en local (en GCP lo reemplaza el 0009);
  - [0003](docs/adr/0003-observability-backends-at-zero-cost.md) observabilidad a costo cero;
  - [0004](docs/adr/0004-auth-tokens-and-sidecar.md) access tokens y el sidecar;
  - [0005](docs/adr/0005-seat-holds-in-postgres.md) holds de asientos en Postgres; la prueba de carga dejó a Redis fuera;
  - [0006](docs/adr/0006-orders-grpc-and-service-identity.md) orders: idempotencia a través de gRPC, identidad de servicio, gRPC por el sidecar;
  - [0007](docs/adr/0007-payment-saga-by-events.md) la saga de pagos sobre eventos, las compensaciones y la deuda de Python duplicado;
  - [0008](docs/adr/0008-notifier-and-gateway-resilience.md) notificaciones por WebSocket con tickets de un solo uso, y el rate limit, los breakers y los deadlines del gateway;
  - [0009](docs/adr/0009-gcp-cloud-run-and-pubsub.md) GCP: Cloud Run que escala a cero, push de Pub/Sub en vez de NATS, la tabla de costos y las limitaciones conocidas;
  - [0010](docs/adr/0010-business-accounts-and-refresh-tokens.md) cuentas de negocio y roles, un miembro por negocio en v1, refresh tokens que rotan con detección de reúso.
  - [0011](docs/adr/0011-a-lost-refresh-answer.md) un refresh token gastado cuyo sucesor no se ha usado es una respuesta perdida, no un robo;
  - [0012](docs/adr/0012-container-images-smaller-faster-hardened.md) imágenes de contenedor: más pequeñas, más rápidas de construir y endurecidas;
  - [0013](docs/adr/0013-promotions-service.md) códigos de referido y descuentos en su propio servicio;
  - [0014](docs/adr/0014-unpublish-and-the-audit-log.md) volver un evento a borrador, y el registro de auditoría en la misma transacción;
  - [0015](docs/adr/0015-reporting-service.md) reportes contados desde un registro de mensajes, en un servicio que nadie espera;
  - [0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md) un solo adaptador para el proveedor de pagos, y un doble local de su servidor.
- [Hechos verificados](docs/verified-facts.md): solo resultados medidos

## Licencia

[MIT](LICENSE)
