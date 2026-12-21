# {{.Name}} 应用配置
app: "{{.Name}}"

http:
  addr: ":8080"

log:
  level: "info"
  format: "json"
{{if .WithEtcd}}
registry:
  type: "etcd"
  endpoints:
    - "127.0.0.1:2379"
  config:
    prefix: "/beauty"
{{end}}
