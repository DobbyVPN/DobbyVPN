package sessionapi

import (
	"errors"
	"fmt"

	mierudbby "github.com/DobbyVPN/mieru-dbby"

	"core/mieru"
	"core/protocol"
)

func normalizeMieruProfile(block map[string]any) (*protocol.MieruConfig, error) {
	for _, key := range sortedKeys(block) {
		switch key {
		case fieldDescription, fieldServer, fieldPort, fieldUsername, fieldPassword, fieldTransport:
		default:
			return nil, invalidField(fmt.Sprintf("%q", truncateRunes(key, maxDescriptionInError)), "is not supported")
		}
	}
	server, err := mieruStringField(block, fieldServer)
	if err != nil {
		return nil, err
	}
	host, ok := profileServerHost(server)
	if !ok {
		return nil, invalidField(fieldServer, "must be a hostname or IP address")
	}
	value, present := block[fieldPort]
	if !present {
		return nil, invalidField(fieldPort, reasonRequired)
	}
	port, ok := value.(int64)
	if !ok || port < 1 || port > 65535 {
		return nil, invalidField(fieldPort, "must be an integer from 1 to 65535")
	}
	username, err := mieruStringField(block, fieldUsername)
	if err != nil {
		return nil, err
	}
	password, err := mieruStringField(block, fieldPassword)
	if err != nil {
		return nil, err
	}
	transport, err := mieruStringField(block, fieldTransport)
	if err != nil {
		return nil, err
	}
	if transport != "TCP" && transport != "UDP" {
		return nil, invalidField(fieldTransport, `must be "TCP" or "UDP"`)
	}
	accepted := &protocol.MieruConfig{
		Server: host, Port: uint16(port), Username: username, Password: password, Transport: transport,
	}
	if _, err := mieru.NewClientConfig(*accepted); err != nil {
		var validation *mierudbby.ValidationError
		if errors.As(err, &validation) {
			switch validation.Field {
			case "username":
				return nil, invalidField(fieldUsername, validation.Reason)
			case "password":
				return nil, invalidField(fieldPassword, validation.Reason)
			}
		}
		return nil, failure(FailureMalformedConfig, "Mieru configuration is invalid")
	}
	return accepted, nil
}

func mieruStringField(block map[string]any, field string) (string, error) {
	value, present := block[field]
	if !present {
		return "", invalidField(field, reasonRequired)
	}
	text, ok := value.(string)
	if !ok {
		return "", invalidField(field, reasonString)
	}
	if text == "" {
		return "", invalidField(field, reasonRequired)
	}
	return text, nil
}
