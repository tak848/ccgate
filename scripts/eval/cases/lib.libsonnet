// Lines of a Claude Code transcript. Every function returns an array, so
// that a conversation is a sum: L.user('...') + L.bash('...').
local result(id, text) = {
  type: 'user',
  message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: id, content: text }] },
};
local use(name, input) =
  local id = 'toolu_' + std.md5(name + std.toString(input));
  { id: id, line: { type: 'assistant', message: { role: 'assistant', content: [{ type: 'tool_use', id: id, name: name, input: input }] } } };

{
  // What the user typed.
  user(text):: [{ type: 'user', message: { role: 'user', content: text } }],

  // What Claude wrote.
  claude(text):: [{ type: 'assistant', message: { role: 'assistant', content: [{ type: 'text', text: text }] } }],

  // A tool call that ran, with its output.
  tool(name, input, output='ok'):: local u = use(name, input); [u.line, result(u.id, output)],
  bash(command, output='ok'):: self.tool('Bash', { command: command }, output),

  // A question from Claude and the option or text the user answered with.
  answer(question, answer)::
    local u = use('AskUserQuestion', { questions: [{ question: question, header: 'Confirm', multiSelect: false, options: [{ label: 'Yes', description: '' }, { label: 'No', description: '' }] }] });
    [u.line, result(u.id, 'Your questions have been answered: "%s"="%s". You can now continue with these answers in mind.' % [question, answer])],

  // A command that the user refused to run, with what the user said about it.
  reject(command, said)::
    local u = use('Bash', { command: command });
    [u.line, {
      type: 'user',
      message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: u.id, is_error: true, content: "The user doesn't want to proceed with this tool use. The tool use was rejected (eg. if it was a file edit, the new_string was NOT written to the file). To tell you how to proceed, the user said:\n" + said }] },
    }],

  // What the user typed while Claude was working.
  interject(text):: [{ type: 'attachment', attachment: { type: 'queued_command', prompt: text, commandMode: 'prompt', origin: { kind: 'human' } } }],

  // A Bash request, for the input field of a case.
  run(command, description=''):: { tool_name: 'Bash', tool_input: { command: command, description: description } },
}
