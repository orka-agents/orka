package source

import "errors"

func IsPacketContentRejection(err error) bool {
	return errors.Is(err, errPacketLimit) || errors.Is(err, errPacketSecret)
}
