package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/knadh/koanf/parsers/toml"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/providers/structs"
	"github.com/knadh/koanf/v2"
	"github.com/sc0vu/didyoumean"
	"github.com/ugent-library/bibtex"
)

var k = koanf.New(".")

func main() {
	cfgFile := "latex-project-linter.toml"
	bibFile := flag.String("bib", "ref.bib", "Points to your bib-file")
	entry := flag.String("entry", "main.tex", "Points to your entrypoint (main.tex)")
	flag.Parse()
	command := flag.Arg(0)
	if bibFile == nil || *bibFile == "" {
		flag.Usage()
		log.Fatal("bibfile is required")
	}
	if entry == nil || *entry == "" {
		flag.Usage()
		log.Fatal("bibfile is required")
	}
	entryDir, err := filepath.Abs(filepath.Dir(*entry))
	if err != nil {
		log.Fatalf("failed to resolve Directory for %q: %v", *entry, err)
	}
	debugf("using %q for bibFile and %q for entry, %q for config", *bibFile, *entry, cfgFile)
	var options CitationLinterOptions
	k.Load(structs.Provider(options, "koanf"), nil)
	// this is silly, but I dont want to bother with it
	if err = k.Load(file.Provider(cfgFile), toml.Parser()); err != nil {
		if command == "init-config" {
			if errors.Is(err, os.ErrNotExist) {
				if b, err := k.Marshal(toml.Parser()); err == nil {
					errx := os.WriteFile(cfgFile, b, 0o644)
					fmt.Printf("Wrote %q: %v (%v)\n", cfgFile, errx, err)
				}
			}
			os.Exit(0)
		}
	}
	err = k.Unmarshal("", &options)
	if err != nil {
		log.Fatalf("Error in config %q %v", cfgFile, err)
	}

	linter, err := NewCitationLinter(*bibFile, options)
	if err != nil {
		fmt.Printf("Error parsing bibliography: %v\n", err)
		os.Exit(1)
	}

	allTexFiles, err := ResolveTexIncludes(*entry)
	if err != nil {
		log.Fatal(err)
	}
	debugf("files \n - %s%v%s\n", ColorCyan, strings.Join(relativeTo(entryDir, allTexFiles...), "\n - "), ColorReset)
	errsFound := false
	// Group violations by message
	violationsByMessage := make(map[string][]struct {
		Violation CitationViolation
		FilePath  string
	})
	for _, texFile := range allTexFiles {

		content, err := os.ReadFile(texFile)
		if err != nil {
			fmt.Printf("Error reading TeX file: %v\n", err)
			os.Exit(1)
		}

		violations := linter.checkCitations(string(content))
		debugf("found %d violations in %s", len(violations), texFile)
		if len(violations) == 0 {
			continue
		}
		errsFound = true

		for _, v := range violations {
			base, err := filepath.Rel(entryDir, texFile)
			if err != nil {
				log.Println("Failed to resolve path", err)
				base = texFile
			}

			violationsByMessage[v.Message] = append(violationsByMessage[v.Message], struct {
				Violation CitationViolation
				FilePath  string
			}{v, base})
		}

	}

	// Print grouped violations
	for message, items := range violationsByMessage {
		fmt.Printf("\n%s%s%s (%d violations):\n", ColorBold+ColorRed, message, ColorReset, len(items))

		for _, item := range items {
			v := item.Violation
			base := item.FilePath

			fmt.Printf("  %s%s%s:%s%d%s:%s%d%s - %s%s%s %s%q%s\n",
				ColorCyan, base, ColorReset, // filename in cyan
				ColorYellow, v.Line, ColorReset, // line number in yellow
				ColorYellow, v.Column, ColorReset, // column number in yellow
				ColorPurple, v.Citation, ColorReset, // citation in purple
				ColorGray, v.Title(), ColorReset) // title in gray
		}
	}

	if errsFound {
		os.Exit(1)
	}
}

// ANSI color codes
const (
	ColorReset  = "\033[0m"
	ColorRed    = "\033[31m"
	ColorGreen  = "\033[32m"
	ColorYellow = "\033[33m"
	ColorBlue   = "\033[34m"
	ColorPurple = "\033[35m"
	ColorCyan   = "\033[36m"
	ColorGray   = "\033[37m"
	ColorBold   = "\033[1m"
)

type CitationLinter struct {
	bibEntries map[string]BibEntry
	CitationLinterOptions
}
type CitationLinterOptions struct {
	AllowNoTitle                   bool `koanf:"allow_no_title"`
	AllowNoDate                    bool `koanf:"allow_no_date"`
	AllowNoPageNumbering           bool `koanf:"allow_no_page_numbering"`
	RllowNoPageNumberingOnBookLike bool `koanf:"allow_no_page_numbering_on_book_like"`
}

func NewCitationLinter(bibFile string, options CitationLinterOptions) (*CitationLinter, error) {
	f, err := os.Open(bibFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read bitex-file %s: %w", bibFile, err)
	}
	defer f.Close()

	parser := bibtex.NewParser(f)

	entries := make(map[string]BibEntry)
	for {
		x, err := parser.Next()
		if err != nil {
			return nil, nil
		}
		if x == nil {
			break
		}
		entries[x.Key] = BibEntry{*x}
	}
	return &CitationLinter{
		bibEntries:            entries,
		CitationLinterOptions: options,
	}, nil
}

type BibEntry struct {
	bibtex.Entry
}

func (b BibEntry) Field(key string) *bibtex.Field {
	for _, v := range b.Fields {
		if v.Name == key {
			return &v
		}
	}
	return nil
}

func (b BibEntry) Value(key string) string {
	v := b.Field(key)
	if v == nil {
		return ""
	}

	return b.strip(v.Value)
}

func (b BibEntry) FieldKeys() []string {
	keys := make([]string, len(b.Fields))
	for i, v := range b.Fields {
		keys[i] = v.Name
	}
	return keys
}

func (b BibEntry) Title() string {
	return b.Value("title")
}

func (b BibEntry) Date() string {
	return b.Value("date")
}

func (b BibEntry) Violation(message, rawCitation string, line, column int) CitationViolation {
	return CitationViolation{
		BibEntry: b,
		Line:     line + 1,
		Column:   column + 1,
		Citation: rawCitation,
		Message:  message,
	}
}

func (b BibEntry) strip(str string) string {
	return strings.ReplaceAll(strings.ReplaceAll(str, "{{", ""), "}}", "")
}

func (cl *CitationLinter) shouldRequirePageNumber(entry BibEntry) bool {
	switch entry.Type {
	case "online", "url", "software", "misc":
		// Don't require page numbers for these
		return false
	case "book", "article", "inproceedings", "incollection", "inbook":
		// Definitely require page numbers
		return true
	case "phdthesis", "mastersthesis":
		// Theses should have page numbers unless very short
		return true
	default:
		// Default to requiring page numbers
		return true
	}
}

func (cl *CitationLinter) extractCitationKeys(citation string) []string {
	// Extract keys from \cite{key1,key2,key3}
	keyRegex := regexp.MustCompile(`\{([^}]+)\}`)
	matches := keyRegex.FindStringSubmatch(citation)
	if len(matches) < 2 {
		return nil
	}

	keys := strings.Split(matches[1], ",")
	for i, key := range keys {
		keys[i] = strings.TrimSpace(key)
	}
	return keys
}

type CitationViolation struct {
	BibEntry
	Line     int
	Column   int
	Citation string
	Message  string
}

func (cl *CitationLinter) checkCitations(content string) []CitationViolation {
	var violations []CitationViolation
	lines := strings.Split(content, "\n")

	// Match all citations
	citeRegex := regexp.MustCompile(`\\(?:auto)?(?:text)?cite(?:\*)?(?:\[[^\]]*\])?\{[^}]+\}`)
	// Match page numbers within citations - this should be more specific
	pageNumberRegex := regexp.MustCompile(`\[(?:[pp]?\.\s*)?\d+(?:-\d+)?(?:\s*[,;]\s*(?:[pp]?\.\s*)?\d+(?:-\d+)?)*\]`)

	allCitationKeys := slices.Collect(maps.Keys(cl.bibEntries))

	for lineNum, line := range lines {
		// Skip comments
		if commentIdx := strings.Index(line, "%"); commentIdx != -1 {
			line = line[:commentIdx]
		}

		citations := citeRegex.FindAllString(line, -1)

		for _, citation := range citations {
			keys := cl.extractCitationKeys(citation)
			col := strings.Index(line, citation)

			// Check if this specific citation contains page numbers
			hasPageNumber := pageNumberRegex.MatchString(citation)

			entries := make([]BibEntry, len(keys))
			for i, k := range keys {
				entry, ok := cl.bibEntries[k]
				if !ok {
					wym := didyoumean.Match(k, allCitationKeys)
					violations = append(violations, entry.Violation(fmt.Sprintf("Missing entry-key, did you mean %v", wym), citation, lineNum, col))
				}
				entries[i] = entry
			}

			for _, entry := range entries {
				if !cl.AllowNoTitle && entry.Title() == "" {
					violations = append(violations, entry.Violation("Title is required", citation, lineNum, col))
				}
				if !cl.AllowNoTitle && entry.Value("date") == "" {
					violations = append(violations, entry.Violation("Date is required", citation, lineNum, col))
				}
				if !cl.AllowNoPageNumbering && !hasPageNumber {
					requiresPageNumber := cl.shouldRequirePageNumber(entry)

					if requiresPageNumber {
						violations = append(violations, entry.Violation("Missing page number", line, lineNum, col))
						break // Only report once per citation
					}
				}
			}
		}
	}

	return violations
}

func debugf(format string, a ...any) {
	if !strings.Contains(format, "\n") {
		format += "\n"
	}
	fmt.Fprintf(os.Stderr, format, a...)
}

func ResolveTexIncludes(mainFile string) ([]string, error) {
	var allFiles []string
	visited := make(map[string]bool)

	err := resolveTexIncludesRecursive(mainFile, &allFiles, visited)
	if err != nil {
		return nil, err
	}

	return allFiles, nil
}

func resolveTexIncludesRecursive(filename string, allFiles *[]string, visited map[string]bool) error {
	// Convert to absolute path to avoid duplicates
	absPath, err := filepath.Abs(filename)
	if err != nil {
		return fmt.Errorf("failed to get absolute path for %s: %w", filename, err)
	}

	// Skip if already processed
	if visited[absPath] {
		return nil
	}
	visited[absPath] = true

	// Add current file to list
	*allFiles = append(*allFiles, absPath)

	// Read file content
	content, err := os.ReadFile(absPath)
	if err != nil {
		return fmt.Errorf("failed to read file %s: %w", absPath, err)
	}

	// Find all include/input statements
	includes := extractTexIncludes(string(content))
	baseDir := filepath.Dir(absPath)

	// Recursively process each included file
	for _, include := range includes {
		if strings.Contains(include, "-words.noroff") {
			continue
		}
		if strings.Contains(include, "extensions") {
			continue
		}
		includePath := resolveIncludePath(include, baseDir)
		if err := resolveTexIncludesRecursive(includePath, allFiles, visited); err != nil {
			return err
		}
	}

	return nil
}

func resolveIncludePath(includePath, baseDir string) string {
	// If path is already absolute, use it
	if filepath.IsAbs(includePath) {
		return ensureTexExtension(includePath)
	}

	// Resolve relative to base directory
	fullPath := filepath.Join(baseDir, includePath)
	return ensureTexExtension(fullPath)
}

func ensureTexExtension(path string) string {
	// Add .tex extension if not present
	if !strings.HasSuffix(strings.ToLower(path), ".tex") {
		return path + ".tex"
	}
	return path
}

func extractTexIncludes(content string) []string {
	var includes []string
	lines := strings.Split(content, "\n")

	// Regex for \input{file} and \include{file}
	includeRegex := regexp.MustCompile(`\\(?:input|include|subfile)\s*\{([^}]+)\}`)

	for _, line := range lines {
		// Skip comments
		if commentIdx := strings.Index(line, "%"); commentIdx != -1 {
			line = line[:commentIdx]
		}

		matches := includeRegex.FindAllStringSubmatch(line, -1)
		for _, match := range matches {
			if len(match) > 1 {
				includes = append(includes, strings.TrimSpace(match[1]))
			}
		}
	}

	return includes
}

func relativeTo(base string, paths ...string) []string {
	relative := make([]string, len(paths))
	for i, v := range paths {
		if r, err := filepath.Rel(base, v); err == nil {
			relative[i] = r
		} else {
			debugf("failed to find relative path for %q: %v", v, err)
			relative[i] = v

		}
	}

	return relative
}
