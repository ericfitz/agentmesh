package deploy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"text/template"
)

// Pinned images (plan table "The tool's names").
const (
	postgresImage = "cgr.dev/chainguard/postgres:latest@sha256:0926ac7262a2c1963179eb939cd5d610e1be3ecca90b4b5cad8db8df16fab87e"
	// dexImage is v2.45.1: v2.46.0 and later hang on refresh (docs/tui.md).
	dexImage = "ghcr.io/dexidp/dex:v2.45.1@sha256:8499afd690c437f52301efd2b05b2455da5bd2dfc20332cd697dc9937f808462"
)

// Dex client of the deployment.
const (
	dexClientID    = "agentmesh-deploy"
	dexRedirectURI = "http://127.0.0.1:8765/callback"
	dexUserID      = "agentmesh-deploy-human"
)

// rendered is the files of a deployment besides deployment.json; nil means "not part of this deployment".
type rendered struct{ Compose, ServerEnv, PostgresEnv, Dex []byte }

type composeData struct {
	Project, Image, PostgresImage, DexImage string
	Port                                    string // the published mapping, host side included
	Sibling, Human                          bool
	ExtraHosts                              bool
	DexPort                                 int
	DexHash                                 string
}

var funcs = template.FuncMap{"q": quote}

// quote is a YAML double-quoted scalar (JSON strings are YAML strings).
func quote(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

var composeTmpl = template.Must(template.New("compose").Funcs(funcs).Parse(`name: {{q .Project}}
services:
  server:
    image: {{q .Image}}
    env_file:
      - server.env
    volumes:
      - "trust:/trust"
    ports:
      - {{q .Port}}
    restart: unless-stopped
    stop_grace_period: 60s
{{- if .ExtraHosts}}
    extra_hosts:
      - "host.docker.internal:host-gateway"
{{- end}}
{{- if or .Sibling .Human}}
    depends_on:
{{- if .Sibling}}
      postgres:
        condition: service_healthy
{{- end}}
{{- if .Human}}
      dex:
        condition: service_started
{{- end}}
{{- end}}
{{- if .Sibling}}
  postgres:
    image: {{q .PostgresImage}}
    env_file:
      - postgres.env
    volumes:
      - "pgdata:/var/lib/postgresql/data"
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U agentmesh -d agentmesh"]
      interval: 2s
      timeout: 3s
      retries: 30
{{- end}}
{{- if .Human}}
  dex:
    image: {{q .DexImage}}
    command: ["dex", "serve", "/etc/dex/deploy/config.yaml"]
    volumes:
      - "dexcfg:/etc/dex/deploy"
      - "dexdata:/var/dex"
    ports:
      - {{q .DexPublish}}
    labels:
      agentmesh.deploy.dex-config: {{q .DexLabel}}
{{- end}}
volumes:
  trust: {}
{{- if .Sibling}}
  pgdata: {}
{{- end}}
{{- if .Human}}
  dexcfg: {}
  dexdata: {}
{{- end}}
`))

var dexTmpl = template.Must(template.New("dex").Funcs(funcs).Parse(`issuer: {{q .Issuer}}
storage:
  type: sqlite3
  config:
    file: /var/dex/dex.db
web:
  http: 0.0.0.0:5556
oauth2:
  skipApprovalScreen: true
enablePasswordDB: true
staticPasswords:
  - email: {{q .Email}}
    hash: {{q .Hash}}
    username: human
    userID: {{q .UserID}}
staticClients:
  - id: {{q .ClientID}}
    name: {{q .ClientID}}
    public: true
    redirectURIs:
      - {{q .Redirect}}
`))

// hostPort is "<listen>:<port>:<port>", with brackets around an IPv6 address.
func hostPort(listen string, port, target int) string {
	if a, err := netip.ParseAddr(listen); err == nil && a.Is6() {
		listen = "[" + listen + "]"
	}
	return fmt.Sprintf("%s:%d:%d", listen, port, target)
}

// envWriter writes NAME='value' lines and keeps the first refusal: a value with
// a single quote, a newline or a NUL (last defense; the options checks come first).
type envWriter struct {
	b   strings.Builder
	err error
}

func (w *envWriter) line(name, value string) {
	if badChar(value) {
		if w.err == nil {
			w.err = fmt.Errorf("render: the value of %s holds a single quote, a newline or a NUL", name)
		}
		return
	}
	w.b.WriteString(name + "='" + value + "'\n")
}

// render makes the compose file and the env files from o and nothing else.
func render(s state, o options) (rendered, error) {
	var r rendered
	sibling := o.PostgresDSN == ""
	human := o.Human != ""
	if sibling && o.PostgresPassword == "" {
		return r, fmt.Errorf("render: no password for the sibling Postgres")
	}
	if human && (o.DexPort == 0 || o.DexHash == "") {
		return r, fmt.Errorf("render: a human is set but the Dex port or password hash is not")
	}

	if human {
		var db bytes.Buffer
		err := dexTmpl.Execute(&db, map[string]string{
			"Issuer": dexIssuer(o.DexPort), "Email": o.Human, "Hash": o.DexHash,
			"UserID": dexUserID, "ClientID": dexClientID, "Redirect": dexRedirectURI,
		})
		if err != nil {
			return r, err
		}
		r.Dex = db.Bytes()
	}

	data := struct {
		composeData
		DexPublish, DexLabel string
	}{composeData: composeData{
		Project: s.Project, Image: o.Image, PostgresImage: postgresImage, DexImage: dexImage,
		Port: hostPort(o.Listen, o.Port, o.Port), Sibling: sibling, Human: human, ExtraHosts: !sibling,
	}}
	if human {
		sum := sha256.Sum256(r.Dex)
		data.DexPublish = hostPort("127.0.0.1", o.DexPort, 5556)
		data.DexLabel = hex.EncodeToString(sum[:])
	}
	var cb bytes.Buffer
	if err := composeTmpl.Execute(&cb, data); err != nil {
		return r, err
	}
	r.Compose = cb.Bytes()

	var e envWriter
	e.line("AGENTMESH_SERVER_LISTEN", "0.0.0.0:"+strconv.Itoa(o.Port))
	if sibling {
		e.line("AGENTMESH_SERVER_POSTGRES", "postgres://agentmesh:"+o.PostgresPassword+"@postgres:5432/agentmesh?sslmode=disable")
	} else {
		e.line("AGENTMESH_SERVER_POSTGRES", o.PostgresDSN)
	}
	issuer := o.url()
	if v := o.Settings["issuer"]; v != "" {
		issuer = v
	}
	e.line("AGENTMESH_SERVER_ISSUER", issuer)
	e.line("AGENTMESH_SERVER_REGISTRATION", o.registration())
	e.line("AGENTMESH_SERVER_ROOT_CERTIFICATE_FILE", "/trust/root.pem")
	e.line("AGENTMESH_SERVER_INTERMEDIATE_KEY_FILE", "/trust/intermediate.key")
	e.line("AGENTMESH_SERVER_INSTALLATION_NAME", "deploy-"+s.Name)
	if human {
		e.line("AGENTMESH_SERVER_ISSUERS", fmt.Sprintf(
			`[{"name":"dex","issuer":%s,"jwks_uri":"http://dex:5556/dex/keys","audience":%s,"algorithms":["RS256"],"claims":{"email":"email","subject":"sub"}}]`,
			quote(dexIssuer(o.DexPort)), quote(dexClientID)))
	}
	for _, n := range o.sortedSettings() {
		if n == "issuer" || n == "registration" {
			continue
		}
		e.line("AGENTMESH_SERVER_"+strings.ToUpper(n), o.Settings[n])
	}
	if e.err != nil {
		return r, e.err
	}
	r.ServerEnv = []byte(e.b.String())

	if sibling {
		var p envWriter
		p.line("POSTGRES_DB", "agentmesh")
		p.line("POSTGRES_USER", "agentmesh")
		p.line("POSTGRES_PASSWORD", o.PostgresPassword)
		if p.err != nil {
			return r, p.err
		}
		r.PostgresEnv = []byte(p.b.String())
	}
	return r, nil
}

func dexIssuer(port int) string { return "http://localhost:" + strconv.Itoa(port) + "/dex" }
