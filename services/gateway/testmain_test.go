package gateway_test

import (
	"io"
	"log"
	"os"
	"testing"

	"github.com/aswinsreeraj/arda/pkg/logger"
	"github.com/gin-gonic/gin"
)

func TestMain(m *testing.M) {
	if os.Getenv("ARDA_TEST_LOGS") != "1" {
		gin.SetMode(gin.TestMode)
		gin.DefaultWriter = io.Discard
		gin.DefaultErrorWriter = io.Discard
		log.SetOutput(io.Discard)
		logger.SetDefault(logger.New("gateway-test", "test", io.Discard))
	}
	os.Exit(m.Run())
}
