package api

import "encoding/json"

func DecodeDBInstanceToolArgs(raw []byte, action string) (id int64, after int64, request string, body []byte, err error) {
	fields := map[string]any{}
	var in DBInstanceActionInput
	switch action {
	case "list":
		fields["after_id"] = &after
	case "operation":
		fields["id"], fields["request_id"] = &id, &request
	case "deploy", "start", "stop":
		fields["id"], fields["expected_revision"], fields["request_id"], fields["confirm"] = &id, &in.ExpectedRevision, &in.RequestID, &in.Confirm
	default:
		fields["id"] = &id
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) {
		err = Invalid("invalid database instance arguments")
		return
	}
	if action == "deploy" || action == "start" || action == "stop" {
		body, _ = json.Marshal(in)
	}
	return
}
