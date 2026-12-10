require 'ripper'

path = ARGV.fetch(0)
invalid = ->(reason) { abort "Cannot determine the current version from #{path}: #{reason}." }
source = File.read(path)
invalid.call('invalid Ruby syntax') if source.include?("\0") || !Ripper.sexp(source)

lines = source.lines.map(&:chomp)
repo = 'https://github\.com/alternet-dev/wavefront'
tag = '(v[0-9A-Za-z.+-]+)'
platform = '(?:x86_64-unknown-linux-gnu|aarch64-unknown-linux-gnu|aarch64-apple-darwin)'
archive = %r{\A      url "#{repo}/releases/download/#{tag}/wavefront-bundle-\1-#{platform}\.tar\.gz"\z}
source_url = '    url "https://github.com/alternet-dev/wavefront.git",'
archive_tag = nil
declared_tags = []
in_header = false

# Inspect the renderer's literal declaration lines in executable Ruby. The
# lexer skips text inside comments and strings, and no formula code is run.
Ripper.lex(source).each do |(row, column), token, word, _|
  line = lines.fetch(row - 1)
  if token == :on_kw
    in_header = true if line == 'class WavefrontBundle < Formula'
    in_header = false if word == 'def' || line == 'end'
  elsif token == :on_ident && line == '  test do'
    in_header = false
  end
  next unless token == :on_ident && %w[url version].include?(word)
  next unless line.byteslice(0, column).match?(/\A[ \t]*(?:self\.)?\z/)

  invalid.call('URL or version declaration outside the formula header') unless in_header
  if (match = archive.match(line))
    archive_tag ||= match[1]
  elsif line == source_url && lines[row + 1].to_s.match?(/\A        revision: "[0-9a-f]{40}"\z/)
    match = /\A        tag: "#{tag}",\z/.match(lines[row].to_s)
  elsif word == 'version'
    match = /\A  version "([0-9A-Za-z.+-]+)"\z/.match(line)
  end
  invalid.call("unsupported #{word} declaration") unless match
  declared_tags << (word == 'version' ? "v#{match[1]}" : match[1])
end

invalid.call('missing or conflicting archive tags') unless archive_tag && declared_tags.uniq == [archive_tag]
puts archive_tag
