package server

import "errors"

var (
	ErrRegistrationTxNotIncluded = errors.New("registration tx not included")
	ErrOptoutTxNotIncluded       = errors.New("opt-out tx not included")
	ErrUnableToGetPayload        = errors.New("unable to get payload")
	ErrUnableToMarshalPayload    = errors.New("unable to marshal payload request")
	ErrUnauthenticated           = errors.New("not authenticated")
)
