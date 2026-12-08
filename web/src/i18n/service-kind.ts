// Service kinds (http, grpc, background): the new-service wizard and service settings.
export const serviceKindZh = {
  label: '服务类型',
  kindChangeNote: '修改类型在下次部署后生效，正在运行的实例按原类型继续路由和检查。',
  kinds: {
    http: { name: 'HTTP', hint: '网站和 HTTP API（默认）' },
    grpc: { name: 'gRPC', hint: 'HTTP/2 入口，grpc.health.v1 健康检查' },
    background: { name: '后台任务', hint: '队列消费者等，不监听端口、没有域名' },
    static: { name: '静态站点', hint: '零容器边缘托管，由入口直接响应静态资产' },
  },
  grpcService: 'gRPC 健康检查服务名',
  grpcServiceHint: 'Berth 部署和运行时检查传给 grpc.health.v1 的服务名，例如 pkg.v1.Users。留空则检查整个服务器（入口的检查始终针对整个服务器）',
  healthCommand: '存活检查命令',
  healthCommandHint: '在容器里直接运行（不经过 shell，所以 $PORT 等变量不会展开），退出码 0 即正常。重新部署后生效。留空则容器运行中就算正常',
  backgroundNoDomain: '后台任务不接收流量，不会添加域名。',
  backgroundNote: '后台任务没有端口、域名和 HTTP 健康检查。',
}

export const serviceKindEn: typeof serviceKindZh = {
  label: 'Service type',
  kindChangeNote: 'A type change takes effect with the next deployment; running instances keep routing and health checks of their type.',
  kinds: {
    http: { name: 'HTTP', hint: 'Websites and HTTP APIs (default)' },
    grpc: { name: 'gRPC', hint: 'HTTP/2 ingress, grpc.health.v1 health checks' },
    background: { name: 'Background', hint: 'Queue consumers and the like: no port, no domains' },
    static: { name: 'Static site', hint: 'Zero-container edge hosting served directly by ingress' },
  },
  grpcService: 'gRPC health service name',
  grpcServiceHint: 'The service name Berth’s deploy and runtime checks send to grpc.health.v1, e.g. pkg.v1.Users. Empty checks the whole server (the ingress check always does)',
  healthCommand: 'Liveness command',
  healthCommandHint: 'Run directly in the container (no shell, so $PORT and other variables are not expanded); exit code 0 is healthy. Takes effect with the next deployment. Empty means a running container is healthy',
  backgroundNoDomain: 'Background services receive no traffic, so no domain is added.',
  backgroundNote: 'Background services have no port, domains or HTTP health check.',
}

export const serviceKindJa: typeof serviceKindZh = {
  label: 'サービス種別',
  kindChangeNote: '種別の変更は次回のデプロイから反映されます。稼働中のインスタンスは従来の種別でルーティングとヘルスチェックを継続します。',
  kinds: {
    http: { name: 'HTTP', hint: 'Web サイトおよび HTTP API（デフォルト）' },
    grpc: { name: 'gRPC', hint: 'HTTP/2 イングレス、grpc.health.v1 ヘルスチェック' },
    background: { name: 'バックグラウンド', hint: 'キューコンシューマーなど。ポート公開・ドメインなし' },
    static: { name: '静的サイト', hint: 'コンテナ不要のエッジホスティング。イングレスから直接配信' },
  },
  grpcService: 'gRPC ヘルスチェックサービス名',
  grpcServiceHint: 'Berth のデプロイ時および実行時チェックで grpc.health.v1 に渡すサービス名（例：pkg.v1.Users）。空にするとサーバー全体をチェックします（イングレスからのチェックは常にサーバー全体が対象です）',
  healthCommand: 'ライブネスチェックコマンド',
  healthCommandHint: 'コンテナ内で直接実行されます（シェルを経由しないため $PORT などの変数は展開されません）。終了コード 0 で正常とみなします。次回デプロイから反映されます。空の場合はコンテナ起動中を正常とみなします',
  backgroundNoDomain: 'バックグラウンドサービスはトラフィックを受信しないため、ドメインは追加されません。',
  backgroundNote: 'バックグラウンドサービスにはポート、ドメイン、HTTP ヘルスチェックがありません。',
}

export const serviceKindEs: typeof serviceKindZh = {
  label: 'Tipo de servicio',
  kindChangeNote: 'El cambio de tipo surte efecto en el próximo despliegue; las instancias en ejecución mantienen el enrutamiento y las comprobaciones de estado de su tipo anterior.',
  kinds: {
    http: { name: 'HTTP', hint: 'Sitios web y APIs HTTP (predeterminado)' },
    grpc: { name: 'gRPC', hint: 'Ingress HTTP/2, comprobaciones de estado grpc.health.v1' },
    background: { name: 'Segundo plano', hint: 'Consumidores de colas y tareas similares: sin puerto ni dominios' },
    static: { name: 'Sitio estático', hint: 'Alojamiento edge sin contenedores, servido directamente por ingress' },
  },
  grpcService: 'Nombre del servicio de salud gRPC',
  grpcServiceHint: 'Nombre del servicio que las comprobaciones de despliegue y ejecución de Berth envían a grpc.health.v1, p. ej. pkg.v1.Users. Si se deja vacío, comprueba todo el servidor (la comprobación de ingress siempre lo hace)',
  healthCommand: 'Comando de verificación de vida (liveness)',
  healthCommandHint: 'Se ejecuta directamente en el contenedor (sin shell, por lo que $PORT y otras variables no se expanden); el código de salida 0 indica estado saludable. Surte efecto en el próximo despliegue. Si se deja vacío, basta con que el contenedor esté en ejecución',
  backgroundNoDomain: 'Los servicios en segundo plano no reciben tráfico, por lo que no se añade ningún dominio.',
  backgroundNote: 'Los servicios en segundo plano no tienen puerto, dominios ni comprobación de estado HTTP.',
}
