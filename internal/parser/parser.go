package parser

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"os"

	"github.com/DevLabFoundry/configmanager/v3/config"
	"github.com/DevLabFoundry/configmanager/v3/internal/lexer"
	"github.com/DevLabFoundry/configmanager/v3/internal/log"
	"github.com/DevLabFoundry/configmanager/v3/internal/token"
)

func wrapErr(incompleteToken *config.ParsedTokenConfig, sanitized string, line, position int, etyp error) error {
	return fmt.Errorf("\n- token: (%s%s%s) on line: %d column: %d] %w", incompleteToken.Prefix(), incompleteToken.TokenSeparator(), sanitized, line, position, etyp)
}

var (
	ErrNoEndTagFound                 = errors.New("no corresponding end tag found")
	ErrUnableToReplaceVarPlaceholder = errors.New("variable specified in the content was not found in the environment")
)

type ConfigManagerTokenBlock struct {
	BeginToken  token.Token
	ParsedToken config.ParsedTokenConfig
	EndToken    token.Token
}

type Parser struct {
	l            *lexer.Lexer
	errors       []error
	log          log.ILogger
	currentToken token.Token
	peekToken    token.Token
	config       *config.GenVarsConfig
	environ      []string
}

func New(l *lexer.Lexer, c *config.GenVarsConfig) *Parser {
	p := &Parser{
		l:       l,
		log:     log.New(os.Stderr),
		errors:  []error{},
		config:  c,
		environ: os.Environ(),
	}

	// Read two tokens, so curToken and peekToken are both set
	// first one sets the curToken to the value of peekToken -
	// which at this point is just the first upcoming token
	p.nextToken()
	// second one sets the curToken to the actual value of the first upcoming
	// token and peekToken is the actual second upcoming token
	p.nextToken()

	return p
}

func (p *Parser) WithLogger(logger log.ILogger) *Parser {
	p.log = nil //speed up GC
	p.log = logger
	return p
}

// Parse creates a flat list of ConfigManagerTokenBlock
// In the order they were declared in the source text
//
// The parser does not do a second pass and interprets the source from top to bottom
func (p *Parser) Parse() ([]ConfigManagerTokenBlock, []error) {
	stmts := []ConfigManagerTokenBlock{}

	for !p.currentTokenIs(token.EOF) {
		if p.currentTokenIs(token.BEGIN_CONFIGMANAGER_TOKEN) {
			// continues to read the tokens until it hits an end token or errors
			configManagerToken, err := config.NewParsedToken(p.currentToken.ImpPrefix, *p.config)
			if err != nil {
				return nil, []error{err}
			}
			if stmt := p.buildConfigManagerTokenFromBlocks(configManagerToken); stmt != nil {
				stmts = append(stmts, *stmt)
			}
		}
		p.nextToken()
	}

	return stmts, p.errors
}

func (p *Parser) nextToken() {
	p.currentToken = p.peekToken
	p.peekToken = p.l.NextToken()
}

func (p *Parser) currentTokenIs(t token.TokenType) bool {
	return p.currentToken.Type == t
}

func (p *Parser) peekTokenIs(t token.TokenType) bool {
	return p.peekToken.Type == t
}

func (p *Parser) peekTokenIsEnd() bool {
	endTokens := map[token.TokenType]bool{
		token.AT_SIGN: true, token.QUESTION_MARK: true, token.COLON: true,
		token.SLASH_QUESTION_MARK: true, token.EOF: true,
		// traditional ends of tokens
		token.DOUBLE_QUOTE: true, token.SINGLE_QUOTE: true, token.SPACE: true,
		token.NEW_LINE: true,
	}
	return endTokens[p.peekToken.Type]
}

// buildConfigManagerTokenFromBlocks
func (p *Parser) buildConfigManagerTokenFromBlocks(configManagerToken *config.ParsedTokenConfig) *ConfigManagerTokenBlock {
	currentToken := p.currentToken
	stmt := &ConfigManagerTokenBlock{BeginToken: currentToken}

	// move past current token
	p.nextToken()

	// built as part of the below parser
	sanitizedToken := ""

	// stop on end of file
	for !p.peekTokenIs(token.EOF) {
		// // This is the target state when there is an optional token wrapping
		// // 	e.g. `{{ IMP://path }}`
		// // currently this is untestable
		// if p.peekTokenIs(token.END_CONFIGMANAGER_TOKEN) {
		// 	notFoundEnd = false
		// 	fullToken += p.curToken.Literal
		// 	sanitizedToken += p.curToken.Literal
		// 	stmt.EndToken = p.curToken
		// 	break
		// }

		// when next token is another token
		// i.e. the tokens are adjacent
		if p.peekTokenIs(token.BEGIN_CONFIGMANAGER_TOKEN) {
			sanitizedToken += p.currentToken.Literal
			stmt.EndToken = p.currentToken
			break
		}

		// reached the end of token
		if p.peekTokenIsEnd() {
			sanitizedToken += p.currentToken.Literal
			stmt.EndToken = p.currentToken
			break
		}

		//sample token will be consumed like this
		// AWSSECRETS:///path/to/my/key|lookup.Inside.Object[meta=data]
		//
		// everything is token path until (if any key separator exists)
		// check key separator this marks the end of a normal token path
		//
		// keyLookup and Metadata are optional - is always specified in that order
		if p.currentTokenIs(token.CONFIGMANAGER_TOKEN_KEY_PATH_SEPARATOR) {
			if err := p.buildKeyPathSeparator(configManagerToken); err != nil {
				p.errors = append(p.errors, wrapErr(configManagerToken, sanitizedToken, currentToken.Line, currentToken.Column, err))
				return nil
			}
			// keyPath would have built the keyPath and metadata if any
			break
		}

		// optionally at the end of the path without key separator
		// check metadata there can be a metadata bracket `[key=val,k1=v2]`
		if p.currentTokenIs(token.BEGIN_META_CONFIGMANAGER_TOKEN) {
			if err := p.buildMetadata(configManagerToken); err != nil {
				p.errors = append(p.errors, wrapErr(configManagerToken, sanitizedToken, currentToken.Line, currentToken.Column, err))
				return nil
			}
			break
		}

		sanitizedToken += p.currentToken.Literal

		// when the next token is EOF
		// we want set the current token
		// else it would be lost once the parser is advanced below
		p.nextToken()
		if p.peekTokenIs(token.EOF) {
			sanitizedToken += p.currentToken.Literal
			stmt.EndToken = p.currentToken
			break
		}
	}

	configManagerToken.WithSanitizedToken(sanitizedToken)
	stmt.ParsedToken = *configManagerToken

	return stmt
}

// buildKeyPathSeparator already advanced to the first token
func (p *Parser) buildKeyPathSeparator(configManagerToken *config.ParsedTokenConfig) error {
	// advance to next token i.e. post the path separator
	p.nextToken()
	keyPath := strings.Builder{}
	if p.peekTokenIs(token.EOF) {
		// if the next token EOF we set the path as current token and exit
		// otherwise we would never hit the below loop
		configManagerToken.WithKeyPath(p.currentToken.Literal)
		return nil
	}
	for !p.peekTokenIs(token.EOF) {
		if p.peekTokenIs(token.BEGIN_META_CONFIGMANAGER_TOKEN) {
			// add current token to the keysPath and move onto the metadata
			keyPath.WriteString(p.currentToken.Literal)
			p.nextToken()
			if err := p.buildMetadata(configManagerToken); err != nil {
				return err
			}
			break
		}
		// touching another token or end of token
		if p.peekTokenIs(token.BEGIN_CONFIGMANAGER_TOKEN) || p.peekTokenIsEnd() {
			keyPath.WriteString(p.currentToken.Literal)
			break
		}
		keyPath.WriteString(p.currentToken.Literal)
		p.nextToken()
		if p.peekTokenIs(token.EOF) {
			// check if the next token is EOF once advanced
			// if it is we want to consume current token else it will be skipped
			keyPath.WriteString(p.currentToken.Literal)
			break
		}
	}
	configManagerToken.WithKeyPath(keyPath.String())
	return nil
}

var ErrMetadataEmpty = errors.New("emtpy metadata")

// buildMetadata adds metadata to the ParsedTokenConfig
//
// the providers expect the metadata to be a JSON like string
// we build it from key=value pairs
func (p *Parser) buildMetadata(configManagerToken *config.ParsedTokenConfig) error {
	metadata := strings.Builder{}
	found := false
	if p.peekTokenIs(token.END_META_CONFIGMANAGER_TOKEN) {
		return fmt.Errorf("%w, metadata brackets must include at least one set of key=value pairs", ErrMetadataEmpty)
	}
	p.nextToken()
	for !p.peekTokenIs(token.EOF) {
		// if p.peekTokenIsEnd() {
		// 	// next token is an end of token but no closing `]` found
		// 	return fmt.Errorf("%w, metadata (%s) string has no closing", ErrNoEndTagFound, metadata)
		// }
		if p.peekTokenIs(token.END_META_CONFIGMANAGER_TOKEN) {
			metadata.WriteString(p.currentToken.Literal)
			found = true
			p.nextToken()
			break
		}
		metadata.WriteString(p.currentToken.Literal)
		p.nextToken()
	}
	if metadata.Len() == 0 {
		return fmt.Errorf("%w, metadata brackets must include at least one set of key=value pairs", ErrMetadataEmpty)
	}

	// metadata pairs are expected to be in the form key=value, separated by commas
	mp := strings.SplitSeq(metadata.String(), `,`)
	// metadata object to hold key-value pairs
	mo := map[string]any{}

	for pair := range mp {

		if !strings.Contains(pair, "=") {
			return fmt.Errorf("%w, metadata pair '%s' is not in key=value format", ErrMetadataEmpty, pair)
		}
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) != 2 {
			return fmt.Errorf("%w, metadata pair '%s' is not in key=value format", ErrMetadataEmpty, pair)
		}
		mo[parts[0]] = parts[1]
	}

	b, err := json.Marshal(mo)
	if err != nil {
		return fmt.Errorf("%w, unable to marshal metadata to JSON", ErrMetadataEmpty)
	}

	configManagerToken.WithMetadata(string(b))

	if !found {
		// hit the end of file and no end tag found
		return fmt.Errorf("%w, metadata string has no closing", ErrNoEndTagFound)
	}
	return nil
}

// // buildMetadata adds metadata to the ParsedTokenConfig
// //
// // the providers expect the metadata to be a JSON like string
// // we build it from key=value pairs
// func (p *Parser) buildMetadata(configManagerToken *config.ParsedTokenConfig) error {
// 	metadata := []string{}
// 	// metadata.WriteString(`{`)
// 	// metadata.WriteString(`"`)

// 	found := false
// 	if p.peekTokenIs(token.END_META_CONFIGMANAGER_TOKEN) {
// 		return fmt.Errorf("%w, metadata brackets must include at least one set of key=value pairs", ErrMetadataEmpty)
// 	}
// 	p.nextToken()

// 	// key, val := strings.Builder{}, strings.Builder{}

// 	for !p.peekTokenIs(token.EOF) {
// 		if p.peekTokenIs(token.END_META_CONFIGMANAGER_TOKEN) {
// 			val.WriteString(p.currentToken.Literal)
// 			metadata = append(metadata, val.String())
// 			found = true
// 			// read next token for downstream parsing
// 			p.nextToken()
// 			break
// 		}
// 		if p.currentToken.Type == token.EQUALS {
// 			p.nextToken()
// 			continue
// 		}
// 		if p.currentToken.Type == token.COMMA {
// 			p.nextToken()
// 			continue
// 		}
// 		metadata = append(metadata, p.currentToken.Literal)
// 		p.nextToken()
// 	}

// 	// metadata.WriteString("}")
// 	if len(metadata)%2 != 0 {
// 		return fmt.Errorf("%w, metadata string has an odd number of elements", ErrMetadataEmpty)
// 	}

// 	mo := map[string]any{}

// 	for i := 0; i < len(metadata); i += 2 {
// 		mo[metadata[i]] = metadata[i+1]
// 	}

// 	b, err := json.Marshal(mo)
// 	if err != nil {
// 		return fmt.Errorf("%w, unable to marshal metadata to JSON", ErrMetadataEmpty)
// 	}

// 	configManagerToken.WithMetadata(string(b))

// 	if !found {
// 		// hit the end of file and no end tag found
// 		return fmt.Errorf("%w, metadata string has no closing", ErrNoEndTagFound)
// 	}

// 	return nil
// }
