package cli

import (
	"errors"
	"flag"
	"fmt"
	"os"

	abls "github.com/AnomalyFi/hypersdk/crypto/bls"
	"github.com/ava-labs/avalanchego/ids"

	"github.com/AnomalyFi/anchor/common"
	"github.com/AnomalyFi/anchor/config"
	"github.com/AnomalyFi/anchor/server"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/flashbots/go-boost-utils/bls"
	"github.com/sirupsen/logrus"
)

const (
	genesisForkVersionMainnet = "0x00000000"
	genesisForkVersionSepolia = "0x90000069"
	genesisForkVersionGoerli  = "0x00001020"
	genesisForkVersionHolesky = "0x01017000"

	genesisTimeMainnet = 1606824023
	genesisTimeSepolia = 1655733600
	genesisTimeGoerli  = 1614588812
	genesisTimeHolesky = 1695902400
)

var (
	// errors
	errInvalidLoglevel = errors.New("invalid loglevel")

	// defaults
	defaultLogJSON           = os.Getenv("LOG_JSON") != ""
	defaultLogLevel          = common.GetEnv("LOG_LEVEL", "info")
	defaultListenAddr        = common.GetEnv("BOOST_LISTEN_ADDR", "localhost:18550")
	defaultRelayCheck        = os.Getenv("RELAY_STARTUP_CHECK") != ""
	defaultRelayMinBidEth    = common.GetEnvFloat64("MIN_BID_ETH", 0)
	defaultDisableLogVersion = os.Getenv("DISABLE_LOG_VERSION") == "1" // disables adding the version to every log entry
	defaultDebug             = os.Getenv("DEBUG") != ""
	defaultLogServiceTag     = os.Getenv("LOG_SERVICE_TAG")
	defaultRelays            = os.Getenv("RELAYS")
	defaultRelayMonitors     = os.Getenv("RELAY_MONITORS")
	defaultMaxRetries        = common.GetEnvInt("REQUEST_MAX_RETRIES", 5)

	// mev-boost relay request timeouts (see also https://github.com/AnomalyFi/anchor/issues/287)
	defaultTimeoutMsGetHeader         = common.GetEnvInt("RELAY_TIMEOUT_MS_GETHEADER", 950)   // timeout for getHeader requests
	defaultTimeoutMsGetPayload        = common.GetEnvInt("RELAY_TIMEOUT_MS_GETPAYLOAD", 4000) // timeout for getPayload requests
	defaultTimeoutMsRegisterValidator = common.GetEnvInt("RELAY_TIMEOUT_MS_REGVAL", 3000)     // timeout for registerValidator requests

	relays        relayList
	relayMonitors relayMonitorList

	// cli flags
	printVersion = flag.Bool("version", false, "only print version")
	logJSON      = flag.Bool("json", defaultLogJSON, "log in JSON format instead of text")
	logLevel     = flag.String("loglevel", defaultLogLevel, "minimum loglevel: trace, debug, info, warn/warning, error, fatal, panic")
	logDebug     = flag.Bool("debug", defaultDebug, "shorthand for '-loglevel debug'")
	logService   = flag.String("log-service", defaultLogServiceTag, "add a 'service=...' tag to all log messages")
	logNoVersion = flag.Bool("log-no-version", defaultDisableLogVersion, "disables adding the version to every log entry")

	listenAddr = flag.String("addr", defaultListenAddr, "listen-address for mev-boost server")

	// arcadia
	arcadiaURL = flag.String("arcadia-url", "http://localhost:3000", "arcadia url")
	// this manager bls secret-key is the rollup sequencer secret key, which is used for auth when getPayload
	managerSecrectKey = flag.String("manager-secret-key", "0xsk", "manager's bls secret key")
	chainID           = flag.String("chain-id", "0x96", "chain id of the paired rollup")

	// seq
	seqURI       = flag.String("seq-url", "http://seq.url", "seq url")
	seqNetworkID = flag.Uint64("seq-network-id", 1337, "seq network id")
	seqChainID   = flag.String("seq-chain-id", "2ovyyykSRhNQr3q8kZLsKwKuf1zW26cykpa8wcDN4XETxectxd", "seq chain id")
)

var log = logrus.NewEntry(logrus.New())

// Main starts the mev-boost cli
func Main() {
	// process repeatable flags
	flag.Var(&relays, "relay", "a single relay, can be specified multiple times")
	flag.Var(&relayMonitors, "relay-monitor", "a single relay monitor, can be specified multiple times")

	// parse flags and get started
	flag.Parse()

	// perhaps only print the version
	if *printVersion {
		fmt.Printf("mev-boost %s\n", config.Version) //nolint
		return
	}

	err := setupLogging()
	if err != nil {
		flag.Usage()
		log.WithError(err).Fatal("failed setting up logging")
	}

	managerSKBytes, err := hexutil.Decode(*managerSecrectKey)
	if err != nil {
		log.WithError(err).Fatal("unable to decode manager secret key")
	}
	managerSK, err := bls.SecretKeyFromBytes(managerSKBytes)
	if err != nil {
		log.WithError(err).Fatal("unable to parse manager secret key")
	}
	managerPK, err := bls.PublicKeyFromSecretKey(managerSK)
	if err != nil {
		log.WithError(err).Fatal("unable to derive manager public key")
	}

	managerASK, err := abls.PrivateKeyFromBytes(managerSKBytes)
	if err != nil {
		log.WithError(err).Fatal("unable to parse hypersdk manager secret key")
	}
	seqChainID, err := ids.FromString(*seqChainID)
	if err != nil {
		log.WithError(err).Fatal("unable to parse SEQ chainID")
	}

	seqCli, err := server.NewSeqClient(managerASK, *seqURI, uint32(*seqNetworkID), seqChainID)
	if err != nil {
		log.WithError(err).Fatal("unable to instantiate SEQ client")
	}

	opts := server.BoostServiceOpts{
		Log:           log,
		ListenAddr:    *listenAddr,
		ArcadiaURL:    *arcadiaURL,
		ManagerPubkey: managerPK,
		ChainID:       *chainID,

		SeqClient: seqCli,
	}
	service, err := server.NewBoostService(opts)
	if err != nil {
		log.WithError(err).Fatal("failed creating the server")
	}

	log.Println("listening on", *listenAddr)
	log.Fatal(service.StartHTTPServer())
}

func setupLogging() error {
	// setup logging
	log.Logger.SetOutput(os.Stdout)
	if *logJSON {
		log.Logger.SetFormatter(&logrus.JSONFormatter{
			TimestampFormat: config.RFC3339Milli,
		})
	} else {
		log.Logger.SetFormatter(&logrus.TextFormatter{
			FullTimestamp:   true,
			TimestampFormat: config.RFC3339Milli,
		})
	}
	if *logDebug {
		*logLevel = "debug"
	}
	if *logLevel != "" {
		lvl, err := logrus.ParseLevel(*logLevel)
		if err != nil {
			return fmt.Errorf("%w: %s", errInvalidLoglevel, *logLevel)
		}
		log.Logger.SetLevel(lvl)
	}
	if *logService != "" {
		log = log.WithField("service", *logService)
	}

	// Add version to logs and say hello
	addVersionToLogs := !*logNoVersion
	if addVersionToLogs {
		log = log.WithField("version", config.Version)
		log.Infof("starting mev-boost")
	} else {
		log.Infof("starting mev-boost %s", config.Version)
	}
	log.Debug("debug logging enabled")
	return nil
}
