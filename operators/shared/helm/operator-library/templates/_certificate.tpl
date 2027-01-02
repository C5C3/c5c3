{{/*
Shared certificate template for the operator charts. Defined once here and included
by each operator chart's templates/certificate.yaml with the consuming chart's root
context, so .Chart/.Release/.Values resolve against the operator chart.

The webhook certificate is self-signed. The metrics endpoint has a CA of its own,
because that CA is also the admission list of the endpoint: whoever holds a client
certificate it signed can read the metrics.
*/}}
{{- define "operator-library.certificate" -}}
{{- $metricsHTTPS := ne (include "operator-library.metricsTLS" .) "disabled" }}
{{- if or .Values.webhook.enabled $metricsHTTPS -}}
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: {{ include "operator-library.fullname" . }}-selfsigned
  namespace: {{ .Release.Namespace }}
  labels:
    {{- include "operator-library.labels" . | nindent 4 }}
spec:
  selfSigned: {}
{{- end }}
{{- if .Values.webhook.enabled }}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: {{ include "operator-library.fullname" . }}-webhook
  namespace: {{ .Release.Namespace }}
  labels:
    {{- include "operator-library.labels" . | nindent 4 }}
spec:
  dnsNames:
    - {{ include "operator-library.fullname" . }}.{{ .Release.Namespace }}.svc
    - {{ include "operator-library.fullname" . }}.{{ .Release.Namespace }}.svc.cluster.local
  issuerRef:
    kind: Issuer
    name: {{ include "operator-library.fullname" . }}-selfsigned
  secretName: {{ include "operator-library.fullname" . }}-webhook-cert
{{- end }}
{{- if $metricsHTTPS }}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: {{ include "operator-library.fullname" . }}-metrics-ca
  namespace: {{ .Release.Namespace }}
  labels:
    {{- include "operator-library.labels" . | nindent 4 }}
spec:
  isCA: true
  # A common name holds 64 characters at most, a release name 63.
  commonName: {{ include "operator-library.fullname" . | trunc 53 }}-metrics-ca
  # A leaf keeps the ca.crt it was issued with for up to 60 days, so the CA
  # renews 90 days ahead. It keeps its key: old and new leaves then verify
  # against either CA certificate.
  duration: 26280h
  renewBefore: 2160h
  privateKey:
    algorithm: ECDSA
    size: 256
    rotationPolicy: Never
  issuerRef:
    kind: Issuer
    name: {{ include "operator-library.fullname" . }}-selfsigned
  secretName: {{ include "operator-library.fullname" . }}-metrics-ca-cert
---
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: {{ include "operator-library.fullname" . }}-metrics-ca
  namespace: {{ .Release.Namespace }}
  labels:
    {{- include "operator-library.labels" . | nindent 4 }}
spec:
  ca:
    secretName: {{ include "operator-library.fullname" . }}-metrics-ca-cert
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: {{ include "operator-library.fullname" . }}-metrics
  namespace: {{ .Release.Namespace }}
  labels:
    {{- include "operator-library.labels" . | nindent 4 }}
spec:
  dnsNames:
    - {{ include "operator-library.fullname" . }}.{{ .Release.Namespace }}.svc
    - {{ include "operator-library.fullname" . }}.{{ .Release.Namespace }}.svc.cluster.local
  usages:
    - server auth
  duration: 2160h
  renewBefore: 720h
  privateKey:
    algorithm: ECDSA
    size: 256
  issuerRef:
    kind: Issuer
    name: {{ include "operator-library.fullname" . }}-metrics-ca
  secretName: {{ include "operator-library.fullname" . }}-metrics-cert
---
# For Prometheus and any other scraper. Rendered without a ServiceMonitor too.
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: {{ include "operator-library.fullname" . }}-metrics-client
  namespace: {{ .Release.Namespace }}
  labels:
    {{- include "operator-library.labels" . | nindent 4 }}
spec:
  commonName: metrics-client
  usages:
    - client auth
  duration: 2160h
  renewBefore: 720h
  privateKey:
    algorithm: ECDSA
    size: 256
  issuerRef:
    kind: Issuer
    name: {{ include "operator-library.fullname" . }}-metrics-ca
  secretName: {{ include "operator-library.fullname" . }}-metrics-client-cert
{{- end }}
{{- end }}
