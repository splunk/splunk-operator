{{- if include "splunk-operator.postgresEnabled" . -}}
{{- include "splunk-operator.cnpgContract" . -}}
{{- end -}}
